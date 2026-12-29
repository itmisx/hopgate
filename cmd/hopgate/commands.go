package main

import (
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/itmisx/hopgate/internal/certs"
	"github.com/itmisx/hopgate/internal/cluster"
	"github.com/itmisx/hopgate/internal/config"
	"github.com/itmisx/hopgate/internal/fsutil"
	"github.com/itmisx/hopgate/internal/hostkeys"
	"github.com/itmisx/hopgate/internal/store"
	"github.com/itmisx/hopgate/internal/web"
)

// execute runs a command, which may be next to a running server.
func execute(cfg *config.Config, command, arg string) error {
	db, err := store.Open(cfg.Database, cfg.DataDir, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	if err != nil {
		return err
	}
	defer db.Close()
	switch command {
	case "token":
		token, err := cluster.PeerToken(cfg, db, arg)
		if err != nil {
			return err
		}
		fmt.Println(token)
	case "reset-password":
		password, err := web.ResetAccount(db)
		if err != nil {
			return err
		}
		fmt.Printf("username: %s\npassword: %s\n", web.DefaultUsername, password)
		fmt.Fprintln(os.Stderr, "if hopgate is running, logins with the old password end within seconds")
	case "reset-host-key":
		found, err := hostkeys.Reset(db, arg)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("no host key is remembered for a service %q of this cluster", arg)
		}
		fmt.Fprintln(os.Stderr, "done; restart hopgate if it is running")
	case "reset-certificate":
		if err := certs.Reset(db, cfg.Name); err != nil {
			return err
		}
		fmt.Fprintln(os.Stderr, "done; restart hopgate if it is running")
	case "export":
		b, err := db.Export(cfg.Name)
		if err != nil {
			return err
		}
		if arg == "-" {
			_, err = os.Stdout.Write(b)
			return err
		}
		if err := fsutil.WritePrivate(arg, b); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "saved to %s, which contains credentials in plain text: keep it safe\n", arg)
	case "import":
		in := os.Stdin
		if arg != "-" {
			if in, err = os.Open(arg); err != nil {
				return err
			}
			defer in.Close()
		}
		b, err := io.ReadAll(in)
		if err != nil {
			return err
		}
		if err := web.CheckImport(cfg, b); err != nil {
			return err
		}
		from, saved, err := db.Import(b, cfg.Name, cfg.DataDir)
		if saved != "" {
			fmt.Fprintf(os.Stderr, "what was there before is saved to %s, which contains credentials in plain text\n", saved)
		}
		if err != nil {
			return err
		}
		if from != cfg.Name {
			fmt.Fprintf(os.Stderr, "note: the data is from the cluster %q, but this one is called %q; links to other clusters depend on the name\n", from, cfg.Name)
		}
		fmt.Fprintln(os.Stderr, "imported; restart hopgate if it is running")
	}
	return nil
}
