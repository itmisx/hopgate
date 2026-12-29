package cluster

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/itmisx/hopgate/internal/config"
	"github.com/itmisx/hopgate/internal/kube"
)

// Form is a service as edited in the console. Secrets are write-only:
// left empty, an edit keeps them.
//
// Clusters send it to each other and refuse one with fields that they don't
// know. Fields added after the first release therefore need omitempty.
type Form struct {
	Name               string `json:"name"`
	Type               string `json:"type"`
	Target             string `json:"target"`
	HostHeader         string `json:"hostHeader"`
	InsecureSkipVerify bool   `json:"insecureSkipVerify"`
	Auth               string `json:"auth"` // of ssh: password, key, or ask the user every time
	Username           string `json:"username"`
	Password           string `json:"password,omitempty"`
	PrivateKey         string `json:"privateKey,omitempty"`
	Database           string `json:"database"`
	Kubeconfig         string `json:"kubeconfig,omitempty"`

	AllowedRoles []string `json:"allowedRoles"` // empty means everyone
}

func parseForm(b []byte) (f Form, err error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	return f, dec.Decode(&f)
}

const (
	authPassword = "password"
	authKey      = "key"
	authAsk      = "ask"
)

func formOf(s config.Service) *Form {
	auth := ""
	if s.Type == config.TypeSSH {
		switch {
		case s.Username == "":
			auth = authAsk
		case s.PrivateKey != "":
			auth = authKey
		default:
			auth = authPassword
		}
	}
	return &Form{
		Auth: auth, Name: s.Name, Type: s.Type, Target: s.Target, HostHeader: s.HostHeader,
		InsecureSkipVerify: s.InsecureSkipVerify, Username: s.Username, Database: s.Database, AllowedRoles: s.AllowedRoles,
	}
}

// service checks the form with messages for the user. old is the service being
// edited, if any.
func (f Form) service(old config.Service) (config.Service, error) {
	out := config.Service{Name: f.Name, Type: f.Type}
	fail := func(msg string) (config.Service, error) { return config.Service{}, errors.New(msg) }
	if !config.ValidName(f.Name) {
		return fail("名称最多 30 个字符，仅可包含小写字母、数字和单个连字符")
	}
	if old.Type != "" && old.Type != f.Type {
		return fail("服务类型不可修改，请删除后重新添加")
	}
	for _, r := range f.AllowedRoles {
		if r = strings.TrimSpace(r); r != "" && !slices.Contains(out.AllowedRoles, r) {
			out.AllowedRoles = append(out.AllowedRoles, r)
		}
	}
	target := strings.TrimSpace(f.Target)
	switch f.Type {
	case config.TypeShell:
	case config.TypeWeb:
		out.Target, out.HostHeader, out.InsecureSkipVerify = target, strings.TrimSpace(f.HostHeader), f.InsecureSkipVerify
		if strings.ContainsAny(out.HostHeader, "\r\n/ ") {
			return fail("Host 仅支持域名，可包含端口")
		}
		if out.Validate() != nil {
			return fail("地址格式应为 http://主机:端口 或 https://主机:端口，且不包含路径")
		}
	case config.TypeSSH:
		out.Target = target
		if h, p, err := net.SplitHostPort(target); err != nil || h == "" || p == "" {
			return fail("地址格式应为 主机:端口，如 192.168.1.30:22")
		}
		if f.Auth == authAsk {
			break
		}
		if out.Username = strings.TrimSpace(f.Username); out.Username == "" {
			return fail("请填写用户名")
		}
		// Kept secrets must not reach a server they were not meant for.
		same := old.Target == out.Target && old.Username == out.Username
		switch f.Auth {
		case authPassword:
			if out.Password = f.Password; out.Password == "" && same {
				out.Password = old.Password
			}
			if out.Password == "" {
				return fail("请填写密码")
			}
		case authKey:
			if f.PrivateKey == "" {
				if !same || old.PrivateKey == "" {
					return fail("请填写私钥")
				}
				out.PrivateKey = old.PrivateKey
				break
			}
			out.PrivateKey = strings.TrimSpace(f.PrivateKey) + "\n"
			var locked *ssh.PassphraseMissingError
			if _, err := ssh.ParsePrivateKey([]byte(out.PrivateKey)); errors.As(err, &locked) {
				return fail("不支持带口令的私钥")
			} else if err != nil {
				return fail("私钥格式无效")
			}
		default:
			return fail("请选择认证方式：密码、密钥或连接时输入")
		}
	case config.TypeMySQL, config.TypePostgres:
		out.Target, out.Username, out.Password, out.Database = target, strings.TrimSpace(f.Username), f.Password, strings.TrimSpace(f.Database)
		if h, p, err := net.SplitHostPort(target); err != nil || h == "" || p == "" {
			return fail("地址格式应为 主机:端口，如 192.168.1.40:" + map[string]string{config.TypeMySQL: "3306", config.TypePostgres: "5432"}[f.Type])
		}
		if out.Username == "" {
			return fail("请填写用户名")
		}
		if out.Password == "" && old.Password != "" {
			// Kept secrets must not reach a server they were not meant for.
			if old.Target != out.Target || old.Username != out.Username {
				return fail("请填写密码")
			}
			out.Password = old.Password
		}
	case config.TypeK8s:
		if out.Kubeconfig = strings.TrimSpace(f.Kubeconfig); out.Kubeconfig == "" {
			out.Kubeconfig = old.Kubeconfig
		}
		if _, err := kube.Load(out.Kubeconfig, ""); err != nil {
			return config.Service{}, err
		}
	default:
		return fail("请选择服务类型")
	}
	return out, out.Validate()
}

// kind is a service's type for the audit log, see serviceType in package web.
func kind(s config.Service) string {
	if s.Type == config.TypeSSH || s.Type == config.TypeShell {
		return "terminal"
	}
	return s.Type
}

// describe sums up a service without its secrets.
func describe(s config.Service) string {
	out := s.Type
	if s.Target != "" {
		out += " " + s.Target
	}
	if s.Username != "" {
		out += "，账号 " + s.Username
	}
	if len(s.AllowedRoles) > 0 {
		out += "，允许的角色：" + strings.Join(s.AllowedRoles, "、")
	}
	return out
}
