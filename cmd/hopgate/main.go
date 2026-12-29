// Command hopgate runs a cluster that links to other clusters and gives browser
// access to the web and SSH services they declare.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/itmisx/hopgate/internal/certs"
	"github.com/itmisx/hopgate/internal/cluster"
	"github.com/itmisx/hopgate/internal/config"
	"github.com/itmisx/hopgate/internal/fsutil"
	"github.com/itmisx/hopgate/internal/leader"
	"github.com/itmisx/hopgate/internal/store"
	"github.com/itmisx/hopgate/internal/web"
)

// version is set when a release is built.
var version = "dev"

const usage = `usage: hopgate [-c config.yaml]                          run
       hopgate [-c config.yaml] reset-password           give admin a new password and turn its 2FA off
       hopgate [-c config.yaml] reset-host-key <service> forget the SSH host key of a service
       hopgate [-c config.yaml] reset-certificate        replace the certificate for links, all clusters that connect have to join again
       hopgate [-c config.yaml] token <peer>             print the token which that peer connects to this cluster with
       hopgate [-c config.yaml] export <file>            save users, services and settings to a file, - for the standard output
       hopgate [-c config.yaml] import <file>            replace them by those from a file, - for the standard input
       hopgate -version                                  print the version
`

func main() {
	path := flag.String("c", "config.yaml", "config file")
	showVersion := flag.Bool("version", false, "print the version")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}
	command := flag.Arg(0)
	args, known := map[string]int{"": 0, "reset-password": 1, "reset-host-key": 2, "reset-certificate": 1, "token": 2, "export": 2, "import": 2}[command]
	if !known || flag.NArg() != args {
		flag.Usage()
		os.Exit(2)
	}
	cfg, err := config.Load(*path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "config error:", err)
		os.Exit(1)
	}
	if command != "" {
		if err := execute(cfg, command, flag.Arg(1)); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
		return
	}
	cfg.Version = version
	slog.Info("starting", "version", version, "cluster", cfg.Name)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err = run(ctx, cfg, slog.Default())
	if errors.Is(err, errRestart) {
		// The same process goes on from the beginning, so nobody has to start it
		// again.
		var exe string
		if exe, err = os.Executable(); err == nil {
			err = syscall.Exec(exe, os.Args, os.Environ())
		}
		err = fmt.Errorf("cannot restart, please start it again: %w", err)
	}
	if err != nil {
		slog.Error("stopped", "err", err)
		os.Exit(1)
	}
}

var errRestart = errors.New("restart")

// standingBy tells Kubernetes that this pod is well. Nobody else should ask.
func standingBy(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != web.HealthPath {
		http.Error(w, "standby", http.StatusServiceUnavailable)
	}
}

// run starts everything the config asks for. The first failure stops the rest.
func run(parent context.Context, cfg *config.Config, log *slog.Logger) error {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	var wg sync.WaitGroup
	start := func(f func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := f(); err != nil {
				cancel(err)
			}
		}()
	}
	fail := func(err error) error {
		cancel(err)
		wg.Wait()
		return err
	}

	var serve func(http.Handler) error // starts the web server, or changes what it does
	if h := cfg.HTTP; h != nil {
		var current atomic.Value
		serve = func(handler http.Handler) error {
			if current.Swap(&handler) != nil {
				return nil
			}
			hs := &http.Server{
				Handler:           http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { (*current.Load().(*http.Handler)).ServeHTTP(w, r) }),
				ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
			}
			if h.TLS() {
				var err error
				if hs.TLSConfig, err = certs.Config(h.TLSCert, h.TLSKey, log); err != nil {
					return err
				}
			}
			lis, err := net.Listen("tcp", h.Address)
			if err != nil {
				return err
			}
			context.AfterFunc(ctx, func() { hs.Close() })
			start(func() error {
				var err error
				if h.TLS() {
					err = hs.ServeTLS(lis, "", "")
				} else {
					err = hs.Serve(lis)
				}
				if errors.Is(err, http.ErrServerClosed) {
					return nil
				}
				return err
			})
			return nil
		}
	}

	if cfg.Standby != nil {
		e, err := leader.New(cfg.Standby.Lease, log)
		if err != nil {
			return fail(err)
		}
		fsutil.Allowed = e.Check
		if serve != nil {
			if err := serve(http.HandlerFunc(standingBy)); err != nil {
				return fail(err)
			}
		}
		if err := e.Acquire(ctx); err != nil {
			wg.Wait()
			if parent.Err() != nil {
				return nil
			}
			return context.Cause(ctx)
		}
		keep, stop := context.WithCancel(context.Background())
		kept := make(chan struct{})
		go func() {
			defer close(kept)
			if err := e.Keep(keep); err != nil {
				// Another pod may be at work already, so there is no time to clean up.
				log.Error("stopped at once", "err", err)
				os.Exit(1)
			}
		}()
		defer func() { // after everything else has ended
			stop()
			<-kept
			e.Release()
		}()
	}

	db, err := store.Open(cfg.Database, cfg.DataDir, log)
	if err != nil {
		return fail(err)
	}
	defer db.Close()
	if err := db.Claim(); err != nil {
		return fail(err)
	}
	c, err := cluster.New(cfg, db, log)
	if err != nil {
		return fail(err)
	}

	if l := cfg.Listen; l != nil {
		lis, err := net.Listen("tcp", l.Address)
		if err != nil {
			return fail(err)
		}
		gs := c.NewGRPCServer()
		// Links never end by themselves, so a graceful stop would hang.
		context.AfterFunc(ctx, gs.Stop)
		log.Info("accepting clusters", "address", lis.Addr().String())
		start(func() error { return gs.Serve(lis) })
	}

	if serve != nil {
		handler, err := web.New(cfg, db, c, log)
		if err != nil {
			return fail(err)
		}
		handler.Restart = func() { cancel(errRestart) }
		if err := serve(handler); err != nil {
			return fail(err)
		}
		start(func() error { return handler.Run(ctx) })
		log.Info("web UI ready", "url", cfg.HTTP.PublicURL)
	}

	start(func() error { return c.Run(ctx) })

	<-ctx.Done()
	wg.Wait()
	if parent.Err() != nil {
		return nil // asked to stop
	}
	return context.Cause(ctx)
}
