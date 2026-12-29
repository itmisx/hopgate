package terminal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pkg/sftp"

	"github.com/itmisx/hopgate/internal/config"
	"github.com/itmisx/hopgate/internal/hostkeys"
)

// Shells whose users can read and write files anyway.
var plainShells = []string{"", "sh", "ash", "bash", "dash", "fish", "ksh", "zsh"}

// LocalFiles speaks SFTP for this machine's files as the current user. Relative
// paths start at the home directory. A service that runs some other command
// than a shell may be meant to restrict its users, so it gives no files.
func LocalFiles(command string) (net.Conn, error) {
	name := ""
	if command != "" {
		name = strings.TrimSuffix(filepath.Base(command), ".exe")
	}
	if !slices.Contains(plainShells, name) {
		return nil, errors.New("该服务运行的是自定义命令，不支持文件传输")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = string(filepath.Separator)
	}
	ours, theirs := net.Pipe()
	srv, err := sftp.NewServer(ours, sftp.WithServerWorkingDirectory(home))
	if err != nil {
		return nil, err
	}
	go func() {
		_ = srv.Serve() // closes files left open
		ours.Close()
	}()
	return theirs, nil
}

// SSHFiles speaks SFTP with the server of an SSH service, logged in with the
// credentials from the service's config.
func SSHFiles(ctx context.Context, svc config.Service, keys *hostkeys.Store, log *slog.Logger) (net.Conn, error) {
	client, err := dialSSH(ctx, svc, keys, log)
	if err != nil {
		return nil, err
	}
	defer context.AfterFunc(ctx, func() { client.Close() })()
	fail := func(err error) (net.Conn, error) {
		client.Close()
		return nil, err
	}
	session, err := client.NewSession()
	if err != nil {
		return fail(err)
	}
	in, err := session.StdinPipe()
	if err != nil {
		return fail(err)
	}
	out, err := session.StdoutPipe()
	if err != nil {
		return fail(err)
	}
	if err := session.RequestSubsystem("sftp"); err != nil {
		return fail(fmt.Errorf("目标服务器未启用 SFTP：%w", err))
	}
	ours, theirs := net.Pipe()
	go func() {
		_, _ = io.Copy(in, ours)
		client.Close()
	}()
	go func() {
		_, _ = io.Copy(ours, out)
		ours.Close()
	}()
	return theirs, nil
}
