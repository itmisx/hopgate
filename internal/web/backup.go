package web

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/itmisx/hopgate/internal/cluster"
	"github.com/itmisx/hopgate/internal/config"
	"github.com/itmisx/hopgate/internal/hostkeys"
	"github.com/itmisx/hopgate/internal/store"
)

// export returns the same file as the command, as a string so that browsers
// save it unchanged. It contains all credentials.
func (s *Server) export(r *http.Request, in proof, e *auditEvent) (any, error) {
	if err := s.confirmManage(r, userRequest{Password: in.Password, Code: in.Code}, *e); err != nil {
		return nil, err
	}
	b, err := s.db.Export(s.cluster.Name())
	if err != nil {
		return nil, err
	}
	return map[string]string{"content": string(b)}, nil
}

type importRequest struct {
	proof
	Content string
}

const maxImport = 32 << 20

func (s *Server) handleImport(w http.ResponseWriter, r *http.Request) {
	if s.permitted(w, r, adminOnly) == nil { // before reading that much
		return
	}
	manage(s, adminOnly, auditImport, s.restoreBackup)(w, r)
}

// restoreBackup replaces everything and starts the program again, as all parts
// of it have the old data in memory.
func (s *Server) restoreBackup(r *http.Request, in importRequest, e *auditEvent) (any, error) {
	if err := s.confirmManage(r, userRequest{Password: in.Password, Code: in.Code}, *e); err != nil {
		return nil, err
	}
	b := []byte(in.Content)
	if err := CheckImport(s.cfg, b); err != nil {
		s.log.Warn("the backup cannot be used", "err", err)
		return nil, errors.New("备份文件无效、已损坏或由更高版本导出，未做任何更改，详情见服务日志")
	}
	from, saved, err := s.db.Import(b, s.cluster.Name(), s.cfg.DataDir)
	if errors.Is(err, store.ErrTaken) || errors.Is(err, store.ErrUnavailable) {
		return nil, err
	}
	if err != nil {
		s.log.Error("cannot restore the backup", "err", err)
		return nil, errors.New("恢复失败，未做任何更改，详情见服务日志")
	}
	s.log.Warn("restored a backup, starting again", "from", from, "before", saved)
	e.Detail = "来自集群 " + from
	if s.Restart != nil {
		time.AfterFunc(time.Second, s.Restart) // after the answer
	}
	return map[string]string{"saved": saved}, nil
}

// CheckImport tells if the program could start with a backup.
func CheckImport(cfg *config.Config, b []byte) error {
	log := slog.New(slog.DiscardHandler)
	db, err := store.Memory(log)
	if err != nil {
		return err
	}
	defer db.Close()
	if _, _, err := db.Import(b, cfg.Name, ""); err != nil {
		return err
	}
	if _, err := cluster.New(cfg, db, log); err != nil {
		return fmt.Errorf("the backup is damaged: %w", err)
	}
	for _, name := range []string{store.HostKeys, store.ManagedHostKeys} {
		if _, err := hostkeys.Load(db, name); err != nil {
			return fmt.Errorf("the backup is damaged: %w", err)
		}
	}
	s := &Server{db: db}
	if _, err := s.readOIDC(); err != nil {
		return fmt.Errorf("the backup is damaged: %w", err)
	}
	if _, err := openUsers(db, cfg.HTTP != nil && !cfg.HTTP.DisablePasswordLogin, func() string { return "" }); err != nil {
		return fmt.Errorf("the backup is damaged: %w", err)
	}
	return nil
}
