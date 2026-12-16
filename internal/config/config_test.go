package config

import (
	"errors"
	"flag"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestAppVersion(t *testing.T) {
	c, err := Parse(nil, env(map[string]string{"XDG_STATE_HOME": "/tmp/s"}), "a664daa")
	if err != nil || c.AppVersion != "Other" {
		t.Fatalf("default: %q, %v", c.AppVersion, err)
	}

	_, err = Parse([]string{"--app-version", ""}, env(map[string]string{"XDG_STATE_HOME": "/tmp/s"}), "dev")
	if err == nil || !strings.Contains(err.Error(), "app-version") {
		t.Fatalf("got %v", err)
	}
}

func TestDefaultsAndEnv(t *testing.T) {
	c, err := Parse(nil, env(map[string]string{
		"XDG_STATE_HOME":               "/tmp/s",
		"XDG_RUNTIME_DIR":              "/run/user/1000",
		"PROTON_LOCAL_API_APP_VERSION": "x@1.0.0",
	}), "0.1.0")
	if err != nil {
		t.Fatal(err)
	}

	if c.StateDir != "/tmp/s/proton-local-api" || c.Socket != "/run/user/1000/proton-local-api/api.sock" ||
		c.AdminListen != "127.0.0.1:4530" || c.AppVersion != "x@1.0.0" || c.UserAgent != "proton-local-api/0.1.0" ||
		c.Rate != 2 || c.Burst != 10 {
		t.Fatalf("config %+v", c)
	}
}

func TestLoopbackOnly(t *testing.T) {
	base := map[string]string{"XDG_STATE_HOME": "/tmp/s", "PROTON_LOCAL_API_APP_VERSION": "x@1"}

	for _, args := range [][]string{
		{"--admin-listen", "0.0.0.0:4530"},
		{"--api-listen", "192.168.1.5:9000"},
		{"--admin-listen", ":4530"},
	} {
		if _, err := Parse(args, env(base), "dev"); err == nil {
			t.Errorf("%v accepted", args)
		}
	}

	for _, args := range [][]string{
		{"--admin-listen", "localhost:4530"},
		{"--api-listen", "[::1]:9000"},
	} {
		if _, err := Parse(args, env(base), "dev"); err != nil {
			t.Errorf("%v: %v", args, err)
		}
	}
}

func TestRateBounds(t *testing.T) {
	base := map[string]string{"XDG_STATE_HOME": "/tmp/s", "PROTON_LOCAL_API_APP_VERSION": "x@1"}

	if _, err := Parse([]string{"--rate", "100"}, env(base), "dev"); err == nil {
		t.Error("rate 100 accepted")
	}

	if _, err := Parse([]string{"--burst", "0"}, env(base), "dev"); err == nil {
		t.Error("burst 0 accepted")
	}
}

func TestAllowWrites(t *testing.T) {
	base := map[string]string{"XDG_STATE_HOME": "/tmp/s"}

	c, err := Parse(nil, env(base), "dev")
	if err != nil || c.AllowWrites {
		t.Fatalf("default: %v %v", c.AllowWrites, err)
	}

	if c, err = Parse([]string{"--allow-writes"}, env(base), "dev"); err != nil || !c.AllowWrites {
		t.Fatalf("flag: %v %v", c.AllowWrites, err)
	}

	base["PROTON_LOCAL_API_ALLOW_WRITES"] = "true"
	if c, err = Parse(nil, env(base), "dev"); err != nil || !c.AllowWrites {
		t.Fatalf("env: %v %v", c.AllowWrites, err)
	}

	if c, err = Parse([]string{"--allow-writes=false"}, env(base), "dev"); err != nil || c.AllowWrites {
		t.Fatalf("flag over env: %v %v", c.AllowWrites, err)
	}

	base["PROTON_LOCAL_API_ALLOW_WRITES"] = "yes please"
	if _, err = Parse(nil, env(base), "dev"); err == nil {
		t.Fatal("unparsable env accepted")
	}
}

const (
	token32 = "0123456789abcdef0123456789abcdef"
	other32 = "fedcba9876543210fedcba9876543210"
)

func writeFile(t *testing.T, content string) string {
	t.Helper()

	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	return p
}

func TestTokenSources(t *testing.T) {
	base := map[string]string{"XDG_STATE_HOME": "/tmp/s"}
	file := writeFile(t, token32+"\n")

	cases := []struct {
		name string
		args []string
		env  map[string]string
		want string
	}{
		{"none", nil, nil, ""},
		{"flag", []string{"--api-token", other32}, nil, other32},
		{"env", nil, map[string]string{"PROTON_LOCAL_API_API_TOKEN": other32}, other32},
		{"file, newline trimmed", []string{"--api-token-file", file}, nil, token32},
		{"file from env", nil, map[string]string{"PROTON_LOCAL_API_API_TOKEN_FILE": file}, token32},
		{"file wins over flag", []string{"--api-token-file", file, "--api-token", other32}, nil, token32},
		{"file wins over env", []string{"--api-token-file", file}, map[string]string{"PROTON_LOCAL_API_API_TOKEN": other32}, token32},
		{"flag wins over env", []string{"--api-token", token32}, map[string]string{"PROTON_LOCAL_API_API_TOKEN": other32}, token32},
		{"CRLF trimmed", []string{"--api-token-file", writeFile(t, token32+"\r\n")}, nil, token32},
	}

	for _, c := range cases {
		m := map[string]string{}
		maps.Copy(m, base)
		maps.Copy(m, c.env)

		cfg, err := Parse(c.args, env(m), "dev")
		if err != nil || cfg.APIToken != c.want {
			t.Errorf("%s: %q, %v", c.name, cfg.APIToken, err)
		}
	}

	cfg, err := Parse([]string{"--write-token-file", writeFile(t, other32+"\n")}, env(base), "dev")
	if err != nil || cfg.WriteToken != other32 {
		t.Errorf("write token file: %q, %v", cfg.WriteToken, err)
	}

	m := map[string]string{"PROTON_LOCAL_API_WRITE_TOKEN": other32}
	maps.Copy(m, base)

	if cfg, err = Parse(nil, env(m), "dev"); err != nil || cfg.WriteToken != other32 {
		t.Errorf("write token env: %q, %v", cfg.WriteToken, err)
	}
}

// The token given in the environment must not show in -h output, which
// prints flag defaults.
func TestTokenNotInUsage(t *testing.T) {
	admin32 := strings.Repeat("d", 32)

	var out strings.Builder

	_, err := parse([]string{"-h"}, env(map[string]string{
		"XDG_STATE_HOME":                    "/tmp/s",
		"PROTON_LOCAL_API_API_TOKEN":        token32,
		"PROTON_LOCAL_API_WRITE_TOKEN":      other32,
		"PROTON_LOCAL_API_ADMIN_TOKEN":      admin32,
		"PROTON_LOCAL_API_API_LISTEN":       "127.0.0.1:4531",
		"PROTON_LOCAL_API_ALLOW_WRITES":     "true",
		"PROTON_LOCAL_API_API_HOSTS":        "api.example.test",
		"PROTON_LOCAL_API_INSECURE_NO_AUTH": "false",
	}), "dev", &out)
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("got %v", err)
	}

	if !strings.Contains(out.String(), "-api-token") {
		t.Fatalf("usage lacks the flag:\n%s", out.String())
	}

	if !strings.Contains(out.String(), "-admin-token") {
		t.Fatalf("usage lacks the admin flag:\n%s", out.String())
	}

	if strings.Contains(out.String(), token32) || strings.Contains(out.String(), other32) || strings.Contains(out.String(), admin32) {
		t.Fatalf("usage shows a token:\n%s", out.String())
	}
}

func TestTokenRefusals(t *testing.T) {
	base := map[string]string{"XDG_STATE_HOME": "/tmp/s"}
	short := strings.Repeat("a", 31)

	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"short flag", []string{"--api-token", short}, "at least 32"},
		{"short file", []string{"--api-token-file", writeFile(t, short+"\n")}, "at least 32"},
		{"empty file", []string{"--api-token-file", writeFile(t, "")}, "at least 32"},
		{"missing file", []string{"--api-token-file", filepath.Join(t.TempDir(), "nope")}, "--api-token-file"},
		{"space in token", []string{"--api-token", token32 + " x"}, "spaces"},
		{"short write token", []string{"--write-token", short}, "at least 32"},
		{"short write token file", []string{"--write-token-file", writeFile(t, short)}, "at least 32"},
		{"write token same as API token", []string{"--api-listen", "127.0.0.1:4531", "--api-token", token32, "--write-token", token32}, "differ"},
		{"no-auth with a token", []string{"--api-listen", "127.0.0.1:4531", "--insecure-no-auth", "--api-token", token32}, "cannot both"},
		{"host with port", []string{"--api-hosts", "api.example.test:443"}, "port"},
		{"host with scheme", []string{"--api-hosts", "https://api.example.test"}, "not a host name"},
		{"admin host with port", []string{"--admin-hosts", "admin.example.test:4530"}, "--admin-hosts"},
		{"admin host with path", []string{"--admin-hosts", "admin.example.test/x"}, "--admin-hosts"},
	} {
		_, err := Parse(c.args, env(base), "dev")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}

	m := map[string]string{"PROTON_LOCAL_API_INSECURE_NO_AUTH": "maybe"}
	maps.Copy(m, base)

	if _, err := Parse(nil, env(m), "dev"); err == nil {
		t.Error("unparsable PROTON_LOCAL_API_INSECURE_NO_AUTH accepted")
	}
}

func TestAPIListenOffLoopback(t *testing.T) {
	base := map[string]string{"XDG_STATE_HOME": "/tmp/s"}
	file := writeFile(t, token32+"\n")

	for _, c := range []struct {
		name string
		args []string
		want string // empty: accepted
	}{
		{"loopback, generated token", []string{"--api-listen", "127.0.0.1:4531"}, ""},
		{"loopback, no auth", []string{"--api-listen", "127.0.0.1:4531", "--insecure-no-auth"}, ""},
		{"off loopback, generated token", []string{"--api-listen", "0.0.0.0:4531"}, "off loopback"},
		{"all interfaces, generated token", []string{"--api-listen", ":4531"}, "off loopback"},
		{"off loopback, write token only", []string{"--api-listen", "0.0.0.0:4531", "--write-token", token32}, "off loopback"},
		{"off loopback, token file", []string{"--api-listen", "0.0.0.0:4531", "--api-token-file", file}, ""},
		{"off loopback, token flag", []string{"--api-listen", ":4531", "--api-token", token32}, ""},
		{"off loopback, token and hosts", []string{"--api-listen", ":4531", "--api-token", token32, "--api-hosts", "api.example.test"}, ""},
		{"off loopback, no auth without hosts", []string{"--api-listen", "0.0.0.0:4531", "--insecure-no-auth"}, "--api-hosts"},
		{"off loopback, no auth with hosts", []string{"--api-listen", "0.0.0.0:4531", "--insecure-no-auth", "--api-hosts", "api.example.test"}, ""},
		{"off loopback, no auth with empty hosts", []string{"--api-listen", "0.0.0.0:4531", "--insecure-no-auth", "--api-hosts", " , "}, "--api-hosts"},
		{"admin stays on loopback", []string{"--admin-listen", "0.0.0.0:4530", "--api-token", token32}, "loopback"},
	} {
		_, err := Parse(c.args, env(base), "dev")

		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: %v", c.name, err)
		}
	}

	m := map[string]string{"PROTON_LOCAL_API_API_LISTEN": "0.0.0.0:4531", "PROTON_LOCAL_API_INSECURE_NO_AUTH": "true", "PROTON_LOCAL_API_API_HOSTS": "API.example.test, [fd00::7]"}
	maps.Copy(m, base)

	c, err := Parse(nil, env(m), "dev")
	if err != nil || !c.InsecureNoAuth || !slices.Equal(c.APIHosts, []string{"api.example.test", "fd00::7"}) {
		t.Fatalf("env: %+v %v", c, err)
	}
}

func TestAdminHosts(t *testing.T) {
	base := map[string]string{"XDG_STATE_HOME": "/tmp/s"}

	c, err := Parse([]string{"--admin-hosts", "Admin.example.test, [::2] ,"}, env(base), "dev")
	if err != nil || !slices.Equal(c.AdminHosts, []string{"admin.example.test", "::2"}) {
		t.Fatalf("flag: %v %v", c.AdminHosts, err)
	}

	m := map[string]string{"PROTON_LOCAL_API_ADMIN_HOSTS": "alias.example.test"}
	maps.Copy(m, base)

	if c, err = Parse(nil, env(m), "dev"); err != nil || !slices.Equal(c.AdminHosts, []string{"alias.example.test"}) {
		t.Fatalf("env: %v %v", c.AdminHosts, err)
	}

	// Naming hosts does not move the admin page off loopback.
	if _, err := Parse([]string{"--admin-hosts", "alias.example.test", "--admin-listen", "0.0.0.0:4530"}, env(base), "dev"); err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("admin off loopback: %v", err)
	}
}

func TestAdminToken(t *testing.T) {
	base := map[string]string{"XDG_STATE_HOME": "/tmp/s"}
	file := writeFile(t, token32+"\n")
	third32 := strings.Repeat("c", 32)

	for _, c := range []struct {
		name string
		args []string
		env  map[string]string
		want string
	}{
		{"none", nil, nil, ""},
		{"flag", []string{"--admin-token", other32}, nil, other32},
		{"env", nil, map[string]string{"PROTON_LOCAL_API_ADMIN_TOKEN": other32}, other32},
		{"file, newline trimmed", []string{"--admin-token-file", file}, nil, token32},
		{"file from env", nil, map[string]string{"PROTON_LOCAL_API_ADMIN_TOKEN_FILE": file}, token32},
		{"file wins over flag", []string{"--admin-token-file", file, "--admin-token", other32}, nil, token32},
		{"file wins over env", []string{"--admin-token-file", file}, map[string]string{"PROTON_LOCAL_API_ADMIN_TOKEN": other32}, token32},
		{"flag wins over env", []string{"--admin-token", third32}, map[string]string{"PROTON_LOCAL_API_ADMIN_TOKEN": other32}, third32},
	} {
		m := map[string]string{}
		maps.Copy(m, base)
		maps.Copy(m, c.env)

		cfg, err := Parse(c.args, env(m), "dev")
		if err != nil || cfg.AdminToken != c.want {
			t.Errorf("%s: %q, %v", c.name, cfg.AdminToken, err)
		}
	}

	short := strings.Repeat("a", 31)

	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"short flag", []string{"--admin-token", short}, "--admin-token: the token must be at least 32"},
		{"short file", []string{"--admin-token-file", writeFile(t, short+"\n")}, "--admin-token-file: the token must be at least 32"},
		{"missing file", []string{"--admin-token-file", filepath.Join(t.TempDir(), "nope")}, "--admin-token-file"},
		{"space in token", []string{"--admin-token", token32 + " x"}, "spaces"},
		{"same as API token", []string{"--admin-token", token32, "--api-token", token32}, "admin token must differ"},
		{"same as API token, without a TCP listener", []string{"--admin-token-file", file, "--api-token", token32, "--socket", "/tmp/s.sock"}, "admin token must differ"},
		{"same as write token", []string{"--admin-token", other32, "--api-token", token32, "--write-token", other32}, "admin token must differ"},
	} {
		_, err := Parse(c.args, env(base), "dev")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestAdminListenOffLoopback(t *testing.T) {
	base := map[string]string{"XDG_STATE_HOME": "/tmp/s"}
	file := writeFile(t, token32+"\n")

	for _, c := range []struct {
		name string
		args []string
		env  map[string]string
		want string // empty: accepted
	}{
		{"loopback, no token", []string{"--admin-listen", "127.0.0.1:4530"}, nil, ""},
		{"loopback, token", []string{"--admin-listen", "127.0.0.1:4530", "--admin-token-file", file}, nil, ""},
		{"off loopback, no token", []string{"--admin-listen", "0.0.0.0:4530"}, nil, "off loopback: set --admin-token-file"},
		{"all interfaces, no token", []string{"--admin-listen", ":4530"}, nil, "off loopback"},
		{"off loopback, API and write tokens only", []string{"--admin-listen", "0.0.0.0:4530", "--api-token", token32, "--write-token", other32}, nil, "off loopback"},
		{"off loopback, no-auth API", []string{"--admin-listen", "0.0.0.0:4530", "--insecure-no-auth"}, nil, "off loopback"},
		{"off loopback, token file", []string{"--admin-listen", "0.0.0.0:4530", "--admin-token-file", file}, nil, ""},
		{"off loopback, token flag", []string{"--admin-listen", ":4530", "--admin-token", token32}, nil, ""},
		{"off loopback, token env", nil, map[string]string{
			"PROTON_LOCAL_API_ADMIN_LISTEN": "0.0.0.0:4530",
			"PROTON_LOCAL_API_ADMIN_TOKEN":  token32,
		}, ""},
		{"off loopback, token and hosts", []string{"--admin-listen", ":4530", "--admin-token", token32, "--admin-hosts", "admin.example.test"}, nil, ""},
		{"unparsable address", []string{"--admin-listen", "4530", "--admin-token", token32}, nil, "--admin-listen"},
	} {
		m := map[string]string{}
		maps.Copy(m, base)
		maps.Copy(m, c.env)

		_, err := Parse(c.args, env(m), "dev")

		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: %v", c.name, err)
		}
	}
}
