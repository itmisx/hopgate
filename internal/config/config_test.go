package config

import (
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Services that somebody else added must not lead to this machine, by whatever
// address.
func TestLocal(t *testing.T) {
	for ip, want := range map[string]bool{
		"127.0.0.1": true, "::1": true, "0.0.0.0": true, "::ffff:127.0.0.1": true, "169.254.169.254": true, "fe80::1%en0": true,
		"100.100.100.200": true, "168.63.129.16": true, "fd20:ce::254": true, "fd00:ec2::254": true,
		"192.0.2.1": false, "2001:db8::1": false,
	} {
		if got := isLocal(netip.MustParseAddr(ip)); got != want {
			t.Errorf("%s: %v", ip, got)
		}
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		ip, _, err := net.ParseCIDR(a.String())
		if err != nil {
			continue
		}
		own, _ := netip.AddrFromSlice(ip)
		if !isLocal(own) {
			t.Errorf("own address %s", own)
		}
		if own = own.Unmap(); own.Is4() {
			if _, err := (Service{NoLocal: true}).Dialer().Dial("tcp", net.JoinHostPort(own.String(), "1")); !errors.Is(err, ErrLocal) {
				t.Errorf("%s: %v", own, err)
			}
		}
	}
}

// The example has to work as it is and with everything in it enabled.
func TestExample(t *testing.T) {
	const file = "../../config.example.yaml"
	c, err := Load(file)
	if err != nil {
		t.Fatal(err)
	}
	if c.HTTP == nil || c.Listen != nil || len(c.Services) != 0 {
		t.Errorf("%+v", c)
	}

	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	// Explanations have a single space after the #, settings none or an indentation.
	all := regexp.MustCompile(`(?m)^( *)#([a-z]|  )`).ReplaceAllString(string(b), "$1$2")
	all = strings.ReplaceAll(all, "CHANGE_ME", JoinToken(strings.Repeat("a", 32), strings.Repeat("0", 64)))
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(all), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err = Load(path); err != nil {
		t.Fatalf("%v\n%s", err, all)
	}
	types := map[string]bool{}
	for _, s := range c.Services {
		types[s.Type] = true
	}
	if c.Listen == nil || len(c.Peers) != 1 || len(c.Connect) != 1 || c.HTTP.OIDC == nil || !c.HTTP.TLS() || !c.HTTP.DisablePasswordLogin || c.HTTP.RecordingGB != 10 || len(types) != 5 {
		t.Errorf("not everything was enabled: %+v", c)
	}
}

func TestDatabase(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		`database: "postgres://u:p@db/hopgate"`:                        "",
		`database: "mysql://u:p@db/hopgate"`:                           "",
		`database: "hopgate.db"`:                                       "database must look like",
		"standby: {lease: x}":                                          "standby needs",
		"standby: {lease: x}\ndatabase: \"postgres://u:p@db/hopgate\"": "",
	} {
		file := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(file, []byte("name: a\nlisten: {address: ':7000'}\n"+in+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Load(file)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("%s: %v", in, err)
		}
	}
}
