package web

import (
	"archive/zip"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
)

type fileEntry struct {
	Name     string    `json:"name"`
	Dir      bool      `json:"dir"`
	Link     bool      `json:"link"` // unknown where to until it is opened
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
	Mode     string    `json:"mode"`
}

// handleFiles browses and changes directories.
func (s *Server) handleFiles(w http.ResponseWriter, r *http.Request) {
	var in struct{ Path string }
	t := s.terminalPost(w, r, &in)
	if t == nil {
		return
	}
	action := r.PathValue("action")
	if needed, ok := map[string]permission{"list": filesRead, "mkdir": filesWrite, "delete": filesDelete}[action]; ok && !t.sess.can(needed) {
		s.denyFile(w, t, action, in.Path, needed)
		return
	}
	var out any
	err := t.withFiles(func(ctx context.Context, c *sftp.Client) (err error) {
		p := remotePath(in.Path)
		switch action {
		case "list":
			out, err = listFiles(c, p)
			return err
		case "mkdir":
			if _, err := c.Lstat(p); err == nil {
				return errExists
			}
			err = c.Mkdir(p)
		case "delete":
			if p == "/" || p == "." {
				return errors.New("不允许删除该目录")
			}
			// Either end may break it off.
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			defer context.AfterFunc(r.Context(), cancel)()
			var st fs.FileInfo
			if st, err = c.Lstat(p); err == nil {
				err = removeAll(ctx, c, p, st)
			}
		default:
			return errors.New("unknown action")
		}
		log := s.log.With("user", t.sess.user, "remote", clientIP(r), "cluster", t.cluster, "service", t.service, "action", action, "path", p)
		if err != nil {
			log.Warn("file action failed", "err", err)
		} else {
			log.Info("file action")
		}
		s.recordFile(t, fileAction{Action: action, Path: p, Failed: err != nil})
		return err
	})
	if err != nil {
		writeFileError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

type listing struct {
	Path  string      `json:"path"` // absolute
	File  bool        `json:"file"` // not a directory
	Files []fileEntry `json:"files"`
}

func listFiles(c *sftp.Client, p string) (*listing, error) {
	if !path.IsAbs(p) {
		var err error
		if p, err = c.RealPath(p); err != nil {
			return nil, err
		}
	}
	st, err := c.Stat(p)
	if err != nil {
		return nil, err
	}
	out := &listing{Path: p, File: !st.IsDir(), Files: []fileEntry{}}
	if out.File {
		return out, nil
	}
	infos, err := c.ReadDir(p)
	if err != nil {
		return nil, err
	}
	for _, i := range infos {
		out.Files = append(out.Files, fileEntry{
			Name: i.Name(), Dir: i.IsDir(), Link: i.Mode()&fs.ModeSymlink != 0,
			Size: i.Size(), Modified: i.ModTime(), Mode: strings.ToLower(i.Mode().String()),
		})
	}
	return out, nil
}

// removeAll deletes a file or a directory with its contents. Links are removed,
// not followed.
func removeAll(ctx context.Context, c *sftp.Client, p string, st fs.FileInfo) error {
	if err := ctx.Err(); err != nil {
		return errors.New("删除已中断")
	}
	if !st.IsDir() {
		return c.Remove(p)
	}
	infos, err := c.ReadDir(p)
	if err != nil {
		return err
	}
	// Files side by side, because each costs a round trip.
	var wg sync.WaitGroup
	var mu sync.Mutex
	var first error
	slots := make(chan struct{}, 32)
	for _, i := range infos {
		child := path.Join(p, i.Name())
		if i.IsDir() {
			if err := removeAll(ctx, c, child, i); err != nil {
				wg.Wait()
				return err
			}
			continue
		}
		slots <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-slots; wg.Done() }()
			if err := removeAll(ctx, c, child, i); err != nil {
				mu.Lock()
				defer mu.Unlock()
				if first == nil {
					first = err
				}
			}
		}()
	}
	wg.Wait()
	if first != nil {
		return first
	}
	return c.RemoveDirectory(p)
}

// writeZip packs a directory. What cannot be read is listed in the archive
// instead of spoiling the rest.
func writeZip(c *sftp.Client, root string, w io.Writer) error {
	z := zip.NewWriter(w)
	var skipped []string
	// add only fails if the archive can no longer be written.
	var add func(p, name string, st fs.FileInfo) error
	add = func(p, name string, st fs.FileInfo) error {
		if st.Mode()&fs.ModeSymlink != 0 {
			target, err := c.Stat(p)
			if err != nil || target.IsDir() { // could lead in circles
				skipped = append(skipped, name+"：符号链接")
				return nil
			}
			st = target
		}
		h := &zip.FileHeader{Name: name, Modified: st.ModTime(), Method: zip.Deflate}
		h.SetMode(st.Mode())
		if st.IsDir() {
			infos, err := c.ReadDir(p)
			if err != nil {
				skipped = append(skipped, name+"："+fileError(err))
				return nil
			}
			h.Name, h.Method = name+"/", zip.Store
			if _, err := z.CreateHeader(h); err != nil {
				return err
			}
			for _, i := range infos {
				if err := add(path.Join(p, i.Name()), name+"/"+i.Name(), i); err != nil {
					return err
				}
			}
			return nil
		}
		if !st.Mode().IsRegular() {
			skipped = append(skipped, name+"：不是普通文件")
			return nil
		}
		f, err := c.Open(p)
		if err != nil {
			skipped = append(skipped, name+"："+fileError(err))
			return nil
		}
		defer f.Close()
		e, err := z.CreateHeader(h)
		if err != nil {
			return err
		}
		_, err = f.WriteTo(e)
		return err
	}
	st, err := c.Stat(root)
	if err != nil {
		return err
	}
	base := path.Base(root)
	if !validFileName(base) {
		base = "files"
	}
	if err := add(root, base, st); err != nil {
		return err
	}
	if len(skipped) > 0 {
		e, err := z.Create("未打包的文件.txt")
		if err != nil {
			return err
		}
		if _, err := io.WriteString(e, strings.Join(skipped, "\n")+"\n"); err != nil {
			return err
		}
	}
	return z.Close()
}
