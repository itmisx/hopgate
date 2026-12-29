package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/itmisx/hopgate/internal/fsutil"
)

const fileTime = "20060102-150405"

// takeOver fills an empty database with what is in dir. The files are kept
// under another name.
func (s *Store) takeOver(dir string, log *slog.Logger) error {
	if there, err := s.sealed(); err != nil || len(there) > 0 {
		return err
	}
	all, from := map[string][]byte{}, []string{}
	if s.kind != "sqlite" {
		path := filepath.Join(dir, sqliteFile)
		if _, err := os.Stat(path); err == nil {
			old, err := openSQLite(path, log)
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			all, err = old.All()
			old.Close()
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			from = append(from, path)
		}
	}
	if len(all) == 0 {
		for name, file := range oldFiles {
			path := filepath.Join(dir, file)
			b, err := os.ReadFile(path)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			all[name], from = b, append(from, path)
		}
	}
	if len(all) == 0 {
		return nil
	}
	if err := s.replace(all); err != nil {
		return err
	}
	suffix := ".migrated-" + time.Now().Format(fileTime)
	for _, path := range from {
		if err := os.Rename(path, path+suffix); err != nil {
			log.Warn("cannot rename a file that is no longer used", "err", err)
		}
	}
	slices.Sort(from)
	log.Info("moved the data into the database; the old files can be deleted once all is well", "database", s.kind, "from", strings.Join(from, " "), "renamed", "*"+suffix)
	return nil
}

// backup is what Export writes, the same for all databases.
type backup struct {
	Format  string                     `json:"format"`
	Version int                        `json:"version"`
	Cluster string                     `json:"cluster"`
	Created time.Time                  `json:"created"`
	Data    map[string]json.RawMessage `json:"data"`
}

const backupFormat = "hopgate-backup"

// Export returns everything but the logins, which had better not come back. It
// is not encrypted.
func (s *Store) Export(cluster string) ([]byte, error) {
	all, err := s.All()
	if err != nil {
		return nil, err
	}
	delete(all, Sessions)
	out := backup{Format: backupFormat, Version: 1, Cluster: cluster, Created: time.Now().Truncate(time.Second), Data: map[string]json.RawMessage{}}
	for name, b := range all {
		if !json.Valid(b) { // the certificate
			if b, err = json.Marshal(string(b)); err != nil {
				return nil, err
			}
		}
		out.Data[name] = b
	}
	b, err := json.MarshalIndent(out, "", "  ")
	return append(b, '\n'), err
}

// Import replaces everything by what Export has returned, and returns the name
// of the cluster that was. What was there before is saved to a file in dir.
func (s *Store) Import(b []byte, cluster, dir string) (from, saved string, err error) {
	var in backup
	if err := json.Unmarshal(b, &in); err != nil || in.Format != backupFormat {
		return "", "", errors.New("this is not a file made by the export command")
	}
	if in.Version != 1 {
		return "", "", errors.New("the file was made by a newer version of this program")
	}
	all := map[string][]byte{}
	for name, b := range in.Data {
		if oldFiles[name] == "" || name == Sessions {
			return "", "", fmt.Errorf("the file contains %q, which this version does not know", name)
		}
		var text string
		if json.Unmarshal(b, &text) == nil {
			b = json.RawMessage(text)
		}
		if len(b) == 0 {
			return "", "", fmt.Errorf("the file contains no value for %q", name)
		}
		all[name] = b
	}
	if len(all) == 0 {
		return "", "", errors.New("the file contains no data")
	}
	there, err := s.sealed()
	if err != nil {
		return "", "", err
	}
	if len(there) > 0 {
		old, err := s.Export(cluster)
		if err != nil {
			return "", "", err
		}
		saved = filepath.Join(dir, "before-import-"+time.Now().Format(fileTime)+".json")
		if err := fsutil.WritePrivate(saved, old); err != nil {
			return "", "", err
		}
	}
	return in.Cluster, saved, s.replace(all)
}
