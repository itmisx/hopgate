// Package certs serves a TLS certificate from files that may be renewed while
// the program runs.
package certs

import (
	"crypto/tls"
	"log/slog"
	"os"
	"sync"
	"time"
)

type files struct {
	cert, key string
	log       *slog.Logger

	mu      sync.Mutex
	current *tls.Certificate
	loaded  stamp  // of current
	failed  *stamp // of files that could not be used, to report them only once
}

type stamp [2]struct {
	time time.Time
	size int64
}

// Config returns a server configuration that always uses the latest usable
// certificate. It fails if there is none to begin with.
func Config(cert, key string, log *slog.Logger) (*tls.Config, error) {
	f := &files{cert: cert, key: key, log: log}
	var err error
	if f.loaded, err = f.stat(); err != nil {
		return nil, err
	}
	if err := f.load(); err != nil {
		return nil, err
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: f.get}, nil
}

func (f *files) stat() (s stamp, err error) {
	for i, name := range []string{f.cert, f.key} {
		st, err := os.Stat(name)
		if err != nil {
			return s, err
		}
		s[i].time, s[i].size = st.ModTime(), st.Size()
	}
	return s, nil
}

func (f *files) load() error {
	c, err := tls.LoadX509KeyPair(f.cert, f.key)
	if err == nil {
		f.current = &c
	}
	return err
}

// get runs for every handshake. While the two files don't fit together, which
// happens in the middle of a renewal, the old certificate stays in use.
func (f *files) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now, err := f.stat()
	if err == nil && now == f.loaded {
		return f.current, nil
	}
	if err == nil {
		if err = f.load(); err == nil {
			f.loaded, f.failed = now, nil
			f.log.Info("certificate reloaded", "file", f.cert)
			return f.current, nil
		}
	}
	if f.failed == nil || *f.failed != now {
		f.failed = &now
		f.log.Warn("cannot reload the certificate, keeping the old one", "err", err)
	}
	return f.current, nil
}
