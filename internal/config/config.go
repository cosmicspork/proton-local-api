// Package config reads flags and environment variables.
package config

import (
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Config is the service configuration.
type Config struct {
	StateDir    string
	Socket      string
	APIListen   string
	AdminListen string
	AppVersion  string
	UserAgent   string
	HostURL     string
	Rate        float64
	Burst       int
	Debug       bool
	// AllowWrites enables saving mail drafts and creating calendar events.
	AllowWrites bool
}

// Parse reads args (without the program name) with environment fallbacks.
// Every flag can also be set as PROTON_LOCAL_API_<FLAG>, dashes as
// underscores, e.g. PROTON_LOCAL_API_APP_VERSION.
func Parse(args []string, getenv func(string) string, version string) (Config, error) {
	fs := flag.NewFlagSet("proton-local-api", flag.ContinueOnError)

	env := func(name, def string) string {
		if v := getenv("PROTON_LOCAL_API_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))); v != "" {
			return v
		}

		return def
	}

	stateDir := defaultStateDir(getenv)

	var c Config
	fs.StringVar(&c.StateDir, "state-dir", env("state-dir", stateDir), "directory for session.json, api-token and the cache")
	fs.StringVar(&c.Socket, "socket", env("socket", defaultSocket(getenv, stateDir)), "Unix socket for the data API (empty disables it)")
	fs.StringVar(&c.APIListen, "api-listen", env("api-listen", ""), "also serve the data API on this loopback TCP address, with a bearer token")
	fs.StringVar(&c.AdminListen, "admin-listen", env("admin-listen", "127.0.0.1:4530"), "loopback address for the admin page")
	fs.StringVar(&c.AppVersion, "app-version", env("app-version", DefaultAppVersion(version)), "value of the x-pm-appversion header")
	fs.StringVar(&c.UserAgent, "user-agent", env("user-agent", "proton-local-api/"+version), "User-Agent header sent to Proton")
	fs.StringVar(&c.HostURL, "host-url", env("host-url", ""), "Proton API origin (default: Proton's)")
	fs.BoolVar(&c.Debug, "debug", env("debug", "") != "", "debug logging")

	allowWrites, err := strconv.ParseBool(env("allow-writes", "false"))
	if err != nil {
		return Config{}, errors.New("PROTON_LOCAL_API_ALLOW_WRITES must be true or false")
	}

	fs.BoolVar(&c.AllowWrites, "allow-writes", allowWrites, "allow saving mail drafts and creating calendar events (never sends mail)")

	rate := env("rate", "2")
	burst := env("burst", "10")
	fs.StringVar(&rate, "rate", rate, "sustained requests per second to Proton")
	fs.StringVar(&burst, "burst", burst, "request burst allowed to Proton")

	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}

	if c.Rate, err = strconv.ParseFloat(rate, 64); err != nil || c.Rate <= 0 || c.Rate > 20 {
		return Config{}, fmt.Errorf("--rate must be a number in (0, 20]")
	}

	if c.Burst, err = strconv.Atoi(burst); err != nil || c.Burst < 1 || c.Burst > 50 {
		return Config{}, fmt.Errorf("--burst must be an integer in [1, 50]")
	}

	return c, c.Validate()
}

// DefaultAppVersion is the x-pm-appversion header sent unless overridden. It
// names no official Proton client; hydroxide has sent the same value since
// 2023. The Drive SDK's honest third-party shape with "mail" for "drive"
// (external-mail-proton_local_api@0.1.0-alpha+<commit>) was refused by the
// mail API with code 5002, "Invalid app version", on 2026-12-14.
func DefaultAppVersion(string) string { return "Other" }

// Validate checks the configuration.
func (c Config) Validate() error {
	if c.AppVersion == "" {
		return errors.New("--app-version must not be empty")
	}

	if c.StateDir == "" {
		return errors.New("--state-dir is required")
	}

	if c.Socket == "" && c.APIListen == "" {
		return errors.New("set --socket or --api-listen, or the data API has nowhere to listen")
	}

	if err := requireLoopback("--admin-listen", c.AdminListen); err != nil {
		return err
	}

	if c.APIListen != "" {
		if err := requireLoopback("--api-listen", c.APIListen); err != nil {
			return err
		}
	}

	return nil
}

func requireLoopback(flagName, addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("%s %q: %w", flagName, addr, err)
	}

	if strings.EqualFold(host, "localhost") {
		return nil
	}

	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}

	return fmt.Errorf("%s %q must be a loopback address (127.0.0.1, [::1] or localhost)", flagName, addr)
}

func defaultStateDir(getenv func(string) string) string {
	if d := getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "proton-local-api")
	}

	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".local", "state", "proton-local-api")
	}

	return ""
}

func defaultSocket(getenv func(string) string, stateDir string) string {
	if d := getenv("XDG_RUNTIME_DIR"); d != "" {
		return filepath.Join(d, "proton-local-api", "api.sock")
	}

	if stateDir != "" {
		return filepath.Join(stateDir, "api.sock")
	}

	return ""
}
