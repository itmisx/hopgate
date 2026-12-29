package terminal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"

	"golang.org/x/crypto/ssh"

	"github.com/itmisx/hopgate/internal/config"
	"github.com/itmisx/hopgate/internal/hostkeys"
)

type sshShell struct {
	io.Reader
	io.Writer
	session *ssh.Session
	client  *ssh.Client
}

// LoginSSH opens a shell with the credentials from the service's config.
func LoginSSH(ctx context.Context, svc config.Service, keys *hostkeys.Store, log *slog.Logger) (Backend, error) {
	client, err := dialSSH(ctx, svc, keys, log)
	if err != nil {
		return nil, err
	}
	s := &sshShell{client: client}
	if err := s.start(); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// TestSSH logs in without remembering the host key, whose fingerprint it returns.
func TestSSH(ctx context.Context, svc config.Service, keys *hostkeys.Store) (fingerprint string, err error) {
	if key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(keys.Get(HostKeyID(svc)))); err == nil {
		fingerprint = ssh.FingerprintSHA256(key)
	}
	client, err := login(ctx, svc, keys, func(key ssh.PublicKey) error {
		fingerprint = ssh.FingerprintSHA256(key)
		return nil
	})
	if err != nil {
		return "", err
	}
	client.Close()
	return fingerprint, nil
}

// HostKeyID is under which name the host key of a service is remembered.
func HostKeyID(svc config.Service) string { return svc.Name + " " + svc.Target }

// dialSSH trusts the host key on first use and pins it from then on.
func dialSSH(ctx context.Context, svc config.Service, keys *hostkeys.Store, log *slog.Logger) (*ssh.Client, error) {
	return login(ctx, svc, keys, func(key ssh.PublicKey) error {
		log.Warn("trusting new SSH host key", "service", svc.Name, "fingerprint", ssh.FingerprintSHA256(key))
		return keys.Set(HostKeyID(svc), key)
	})
}

// login calls trust if no host key is remembered yet.
func login(ctx context.Context, svc config.Service, keys *hostkeys.Store, trust func(ssh.PublicKey) error) (*ssh.Client, error) {
	auth, err := credentials(svc)
	if err != nil {
		return nil, err
	}
	id := HostKeyID(svc)
	cfg := &ssh.ClientConfig{
		User: svc.Username, Auth: auth, HostKeyAlgorithms: keys.Algorithms(id),
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			switch keys.Get(id) {
			case hostkeys.Marshal(key):
				return nil
			case "":
				return trust(key)
			}
			return fmt.Errorf("主机密钥已变更，可能存在中间人攻击！当前指纹 %s。如确认是正常变更，请由该集群的管理员在其控制台的“服务”页面重置 %s 的主机指纹。如未启用控制台，请在该集群执行 hopgate reset-host-key %s 并重启",
				ssh.FingerprintSHA256(key), svc.Name, svc.Name)
		},
	}
	conn, err := svc.Dialer().DialContext(ctx, "tcp", svc.Addr())
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	c, chans, reqs, err := ssh.NewClientConn(conn, svc.Target, cfg)
	if err == nil && !stop() {
		err = ctx.Err()
	}
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("ssh login: %w", err)
	}
	return ssh.NewClient(c, chans, reqs), nil
}

func (s *sshShell) start() (err error) {
	if s.session, err = s.client.NewSession(); err != nil {
		return err
	}
	if s.Reader, err = s.session.StdoutPipe(); err != nil {
		return err
	}
	if s.Writer, err = s.session.StdinPipe(); err != nil {
		return err
	}
	if err = s.session.RequestPty("xterm-256color", 24, 80, ssh.TerminalModes{ssh.ECHO: 1}); err != nil {
		return err
	}
	return s.session.Shell()
}

func credentials(svc config.Service) ([]ssh.AuthMethod, error) {
	var out []ssh.AuthMethod
	key := []byte(svc.PrivateKey)
	if svc.PrivateKeyFile != "" {
		var err error
		if key, err = os.ReadFile(svc.PrivateKeyFile); err != nil {
			return nil, err
		}
	}
	if len(key) > 0 {
		signer, err := ssh.ParsePrivateKey(key)
		if err != nil {
			return nil, fmt.Errorf("private key: %w", err)
		}
		out = append(out, ssh.PublicKeys(signer))
	}
	if svc.Password != "" {
		out = append(out, PasswordAuth(svc.Password)...)
	}
	return out, nil
}

// PasswordAuth offers a password in both forms servers may ask for: many (PAM)
// only support the keyboard-interactive one.
func PasswordAuth(password string) []ssh.AuthMethod {
	return []ssh.AuthMethod{
		ssh.Password(password),
		ssh.KeyboardInteractive(func(_, _ string, questions []string, echos []bool) ([]string, error) {
			answers := make([]string, len(questions))
			for i := range questions {
				if !echos[i] {
					answers[i] = password
				}
			}
			return answers, nil
		}),
	}
}

func (s *sshShell) Resize(cols, rows int) error { return s.session.WindowChange(rows, cols) }

func (s *sshShell) Wait() int {
	err := s.session.Wait()
	var exit *ssh.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit):
		return exit.ExitStatus()
	}
	return -1
}

func (s *sshShell) Close() error { return s.client.Close() }
