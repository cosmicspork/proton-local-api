// Command proton-local-api holds a Proton session and serves decrypted
// calendar and mail data over a local JSON API.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/cosmicspork/proton-local-api/internal/admin"
	"github.com/cosmicspork/proton-local-api/internal/api"
	"github.com/cosmicspork/proton-local-api/internal/calendar"
	"github.com/cosmicspork/proton-local-api/internal/config"
	"github.com/cosmicspork/proton-local-api/internal/eventloop"
	"github.com/cosmicspork/proton-local-api/internal/mail"
	"github.com/cosmicspork/proton-local-api/internal/session"
	"github.com/cosmicspork/proton-local-api/internal/store"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:], os.Getenv, nil); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}

		fmt.Fprintln(os.Stderr, "proton-local-api:", err)
		os.Exit(1)
	}
}

// run serves until ctx ends. ready, if set, gets each listener's address once
// all are listening.
func run(ctx context.Context, args []string, getenv func(string) string, ready func(map[string]string)) error {
	cfg, err := config.Parse(args, getenv, version)
	if err != nil {
		return err
	}

	level := slog.LevelInfo
	if cfg.Debug {
		level = slog.LevelDebug
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(log)

	st, err := store.Open(cfg.StateDir)
	if err != nil {
		return err
	}

	sess, err := session.New(session.Config{
		AppVersion:        cfg.AppVersion,
		UserAgent:         cfg.UserAgent,
		HostURL:           cfg.HostURL,
		RequestsPerSecond: cfg.Rate,
		Burst:             cfg.Burst,
		Logger:            log,
		AllowWrites:       cfg.AllowWrites,
	}, st)
	if err != nil {
		return err
	}
	defer sess.Close()

	ctx, stop := context.WithCancel(ctx)
	defer stop()

	startCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	err = sess.Start(startCtx)
	cancel()

	if err != nil {
		return err
	}

	cal := calendar.New(sess).WithWriter(sess)
	mailSvc := mail.New(sess).WithWriter(sess)
	mailSync := mail.NewSync(sess, mail.SyncOptions{Logger: log})
	mailSvc.UseSync(mailSync)

	loop := eventloop.New(sess, st.CacheDir(), log, cal, mailSync)
	defer loop.Close()

	apiHandler := api.New(sess, cal, log).WithMail(mailSvc).WithSync(loop).Handler()

	var servers []*http.Server

	addrs := map[string]string{}

	serve := func(name string, l net.Listener, h http.Handler) {
		srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
		servers = append(servers, srv)

		go func() {
			if err := srv.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("listener stopped", "listener", name, "err", err)
				stop()
			}
		}()

		addrs[name] = l.Addr().String()
		log.Info("listening", "listener", name, "addr", l.Addr().String())
	}

	if cfg.Socket != "" {
		l, err := listenUnix(ctx, cfg.Socket)
		if err != nil {
			return err
		}

		serve("api (unix)", l, api.Guard(apiHandler, ""))
	}

	if cfg.APIListen != "" {
		token, err := st.APIToken()
		if err != nil {
			return err
		}

		l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.APIListen)
		if err != nil {
			return err
		}

		serve("api (tcp)", l, api.Guard(apiHandler, token))
		log.Info("loopback API needs the bearer token", "file", filepath.Join(st.Dir(), "api-token"))
	}

	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.AdminListen)
	if err != nil {
		return err
	}

	serve("admin", l, admin.New(sess, version, l.Addr().String(), log).WithSync(loop).Handler())
	log.Info("session", "state", sess.State(), "writes", cfg.AllowWrites)

	if ready != nil {
		ready(addrs)
	}

	<-ctx.Done()
	log.Info("shutting down")

	// Ends open event streams, which Shutdown would otherwise wait on.
	loop.Close()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for _, srv := range servers {
		_ = srv.Shutdown(shutdownCtx)
	}

	if cfg.Socket != "" {
		_ = os.Remove(cfg.Socket)
	}

	return nil
}

// listenUnix creates the socket in a 0700 directory with mode 0600,
// replacing a stale socket but nothing else.
func listenUnix(ctx context.Context, path string) (net.Listener, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}

	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // a directory needs its execute bit
		return nil, err
	}

	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&fs.ModeSocket == 0 {
			return nil, fmt.Errorf("%s exists and is not a socket", path)
		}

		if c, err := (&net.Dialer{}).DialContext(ctx, "unix", path); err == nil {
			_ = c.Close()
			return nil, fmt.Errorf("%s is in use by another process", path)
		}

		if err := os.Remove(path); err != nil {
			return nil, err
		}
	}

	l, err := (&net.ListenConfig{}).Listen(ctx, "unix", path)
	if err != nil {
		return nil, err
	}

	if err := os.Chmod(path, 0o600); err != nil {
		_ = l.Close()
		return nil, err
	}

	return l, nil
}
