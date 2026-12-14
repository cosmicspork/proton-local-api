package config

import (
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
