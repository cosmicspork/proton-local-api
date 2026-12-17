// Package config reads flags and environment variables.
package config

import (
	"errors"
	"flag"
	"fmt"
	"io"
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
	// AllowWrites enables saving mail drafts, user labels and Archive, and
	// creating calendar events.
	AllowWrites bool

	// APIToken is the bearer token the TCP listener asks for, from
	// --api-token-file or --api-token. Empty means a token generated into the
	// state directory, which only a loopback listener accepts.
	APIToken string
	// WriteToken, when set, is the only token the TCP listener's write routes
	// accept, and it is accepted for nothing else.
	WriteToken string
	// InsecureNoAuth serves the TCP listener without an API token.
	InsecureNoAuth bool
	// APIHosts are the Host names the TCP listener answers to, lowercase and
	// without ports.
	APIHosts []string
	// AdminHosts are Host names the admin page answers to besides loopback
	// names, lowercase and without ports.
	AdminHosts []string
	// AdminToken, when set, is the password every admin request needs
	// (HTTP Basic, any user name), and it lets the admin page leave
	// loopback.
	AdminToken string
}

// MinTokenLength is the shortest API, write or admin token accepted.
const MinTokenLength = 32

// Parse reads args (without the program name) with environment fallbacks.
// Every flag can also be set as PROTON_LOCAL_API_<FLAG>, dashes as
// underscores, e.g. PROTON_LOCAL_API_APP_VERSION.
func Parse(args []string, getenv func(string) string, version string) (Config, error) {
	return parse(args, getenv, version, os.Stderr)
}

// parse is Parse with usage and flag errors written to out.
func parse(args []string, getenv func(string) string, version string, out io.Writer) (Config, error) {
	fs := flag.NewFlagSet("proton-local-api", flag.ContinueOnError)
	fs.SetOutput(out)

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
	fs.StringVar(&c.APIListen, "api-listen", env("api-listen", ""), "also serve the data API on this TCP address (off loopback only with --api-token-file or --api-token)")
	fs.StringVar(&c.AdminListen, "admin-listen", env("admin-listen", "127.0.0.1:4530"), "address for the admin page (off loopback only with --admin-token-file or --admin-token)")
	fs.StringVar(&c.AppVersion, "app-version", env("app-version", DefaultAppVersion(version)), "value of the x-pm-appversion header")
	fs.StringVar(&c.UserAgent, "user-agent", env("user-agent", "proton-local-api/"+version), "User-Agent header sent to Proton")
	fs.StringVar(&c.HostURL, "host-url", env("host-url", ""), "Proton API origin (default: Proton's)")
	fs.BoolVar(&c.Debug, "debug", env("debug", "") != "", "debug logging")

	allowWrites, err := strconv.ParseBool(env("allow-writes", "false"))
	if err != nil {
		return Config{}, errors.New("PROTON_LOCAL_API_ALLOW_WRITES must be true or false")
	}

	fs.BoolVar(&c.AllowWrites, "allow-writes", allowWrites, "allow saving mail drafts, user labels and Archive, and creating calendar events (never sends or deletes mail)")

	insecureNoAuth, err := strconv.ParseBool(env("insecure-no-auth", "false"))
	if err != nil {
		return Config{}, errors.New("PROTON_LOCAL_API_INSECURE_NO_AUTH must be true or false")
	}

	fs.BoolVar(&c.InsecureNoAuth, "insecure-no-auth", insecureNoAuth, "serve the TCP listener without an API token (anyone who reaches it can read)")

	apiHosts := env("api-hosts", "")
	fs.StringVar(&apiHosts, "api-hosts", apiHosts, "comma-separated Host names the TCP listener answers to")

	adminHosts := env("admin-hosts", "")
	fs.StringVar(&adminHosts, "admin-hosts", adminHosts, "comma-separated Host names the admin page answers to besides loopback names")

	// Token values are read from the environment after parsing rather than
	// used as flag defaults, so that -h never prints them.
	var apiTokenFile, apiToken, writeTokenFile, writeToken, adminTokenFile, adminToken string

	fs.StringVar(&apiTokenFile, "api-token-file", env("api-token-file", ""), "file holding the API token for the TCP listener")
	fs.StringVar(&apiToken, "api-token", "", "API token for the TCP listener (prefer the file or PROTON_LOCAL_API_API_TOKEN; arguments show in ps)")
	fs.StringVar(&writeTokenFile, "write-token-file", env("write-token-file", ""), "file holding the token the TCP listener's write routes accept")
	fs.StringVar(&writeToken, "write-token", "", "token the TCP listener's write routes accept (prefer the file or PROTON_LOCAL_API_WRITE_TOKEN)")
	fs.StringVar(&adminTokenFile, "admin-token-file", env("admin-token-file", ""), "file holding the admin page's password (HTTP Basic, any user name)")
	fs.StringVar(&adminToken, "admin-token", "", "the admin page's password (prefer the file or PROTON_LOCAL_API_ADMIN_TOKEN)")

	rate := env("rate", "2")
	burst := env("burst", "10")
	fs.StringVar(&rate, "rate", rate, "sustained requests per second to Proton")
	fs.StringVar(&burst, "burst", burst, "request burst allowed to Proton")

	if err := fs.Parse(args); err != nil {
		return Config{}, err
	}

	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })

	if !set["api-token"] {
		apiToken = env("api-token", "")
	}

	if !set["write-token"] {
		writeToken = env("write-token", "")
	}

	if !set["admin-token"] {
		adminToken = env("admin-token", "")
	}

	if c.APIToken, err = readToken("--api-token-file", apiTokenFile, "--api-token", apiToken); err != nil {
		return Config{}, err
	}

	if c.WriteToken, err = readToken("--write-token-file", writeTokenFile, "--write-token", writeToken); err != nil {
		return Config{}, err
	}

	if c.AdminToken, err = readToken("--admin-token-file", adminTokenFile, "--admin-token", adminToken); err != nil {
		return Config{}, err
	}

	if c.APIHosts, err = parseHosts("--api-hosts", apiHosts); err != nil {
		return Config{}, err
	}

	if c.AdminHosts, err = parseHosts("--admin-hosts", adminHosts); err != nil {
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

	if err := c.validateAdmin(); err != nil {
		return err
	}

	if c.APIListen != "" {
		if err := c.validateAPIListen(); err != nil {
			return err
		}
	}

	return nil
}

// validateAdmin keeps the admin page, which takes the mailbox password, on
// loopback unless it has a token of its own. The token must differ from the
// data API's tokens, so that a client holding those cannot reach the page
// and revoke the session.
func (c Config) validateAdmin() error {
	if c.AdminToken != "" && (c.AdminToken == c.APIToken || c.AdminToken == c.WriteToken) {
		return errors.New("the admin token must differ from the API token and the write token")
	}

	loopback, err := IsLoopbackAddr(c.AdminListen)
	if err != nil {
		return fmt.Errorf("--admin-listen %q: %w", c.AdminListen, err)
	}

	if !loopback && c.AdminToken == "" {
		return fmt.Errorf("--admin-listen %q is off loopback: set --admin-token-file or --admin-token, or use a loopback address (127.0.0.1, [::1] or localhost)", c.AdminListen)
	}

	return nil
}

// validateAPIListen fails closed: off loopback, the TCP listener needs a
// configured token, or --insecure-no-auth with --api-hosts.
func (c Config) validateAPIListen() error {
	loopback, err := IsLoopbackAddr(c.APIListen)
	if err != nil {
		return fmt.Errorf("--api-listen %q: %w", c.APIListen, err)
	}

	if c.WriteToken != "" && c.WriteToken == c.APIToken {
		return errors.New("the write token must differ from the API token")
	}

	switch {
	case c.InsecureNoAuth && c.APIToken != "":
		return errors.New("--insecure-no-auth and an API token (--api-token-file, --api-token) cannot both be set")
	case c.InsecureNoAuth && !loopback && len(c.APIHosts) == 0:
		return fmt.Errorf("--api-listen %q is off loopback: --insecure-no-auth there needs --api-hosts", c.APIListen)
	case !c.InsecureNoAuth && !loopback && c.APIToken == "":
		return fmt.Errorf("--api-listen %q is off loopback: set --api-token-file or --api-token (the generated token is for loopback only), or --insecure-no-auth with --api-hosts", c.APIListen)
	}

	return nil
}

// IsLoopbackAddr reports whether a listen address (host:port) is on
// loopback. An empty host listens on every interface, so it is not.
func IsLoopbackAddr(addr string) (bool, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false, err
	}

	if strings.EqualFold(host, "localhost") {
		return true, nil
	}

	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback(), nil
}

// readToken returns the token in file (with a trailing newline trimmed) if
// file is set, else value. Either way it must be at least MinTokenLength
// characters and printable, without spaces.
func readToken(fileFlag, file, valueFlag, value string) (string, error) {
	source := valueFlag

	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("%s: %w", fileFlag, err)
		}

		value, source = strings.TrimRight(string(b), "\r\n"), fileFlag
	}

	if value == "" && file == "" {
		return "", nil
	}

	if len(value) < MinTokenLength {
		return "", fmt.Errorf("%s: the token must be at least %d characters", source, MinTokenLength)
	}

	for _, r := range value {
		if r <= ' ' || r == 0x7f {
			return "", fmt.Errorf("%s: the token must not contain spaces or control characters", source)
		}
	}

	return value, nil
}

// parseHosts reads --api-hosts or --admin-hosts: host names or IP addresses,
// without scheme, path or port.
func parseHosts(flagName, list string) ([]string, error) {
	var hosts []string

	for _, h := range strings.Split(list, ",") {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			continue
		}

		if strings.ContainsAny(h, "/@ ") {
			return nil, fmt.Errorf("%s: %q is not a host name", flagName, h)
		}

		if _, _, err := net.SplitHostPort(h); err == nil {
			return nil, fmt.Errorf("%s: %q has a port; name the host only", flagName, h)
		}

		hosts = append(hosts, strings.Trim(h, "[]"))
	}

	return hosts, nil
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
