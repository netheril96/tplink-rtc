package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/netheril96/tplink-rtc/internal/auth"
	"github.com/netheril96/tplink-rtc/internal/clock"
	"github.com/netheril96/tplink-rtc/internal/config"
	"github.com/netheril96/tplink-rtc/internal/hub"
	"github.com/netheril96/tplink-rtc/internal/playback"
	"github.com/netheril96/tplink-rtc/internal/ptz"
	"github.com/netheril96/tplink-rtc/internal/recorder"
	"github.com/netheril96/tplink-rtc/internal/rtc"
	"github.com/netheril96/tplink-rtc/internal/server"
	"github.com/netheril96/tplink-rtc/internal/server/www"
	"github.com/netheril96/tplink-rtc/internal/tplinkhttp"
)

const shutdownTimeout = 10 * time.Second

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, stop, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "tplink-rtc: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, stopSignals func(), args []string, _ io.Writer, stderr io.Writer) error {
	fs := flag.NewFlagSet("tplink-rtc", flag.ContinueOnError)
	fs.SetOutput(stderr)

	configPath := fs.String("config", "config.yaml", "path to YAML configuration file")
	logLevelStr := fs.String("log-level", "info", "log level (debug, info, warn, error)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}

	level, err := parseLogLevel(*logLevelStr)
	if err != nil {
		return err
	}

	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))

	cfg, err := config.LoadFile(*configPath)
	if err != nil {
		return err
	}

	clk := clock.Real()

	guard, err := auth.New(cfg.Auth, cfg.HTTP, clk, auth.WithLoginTemplate(www.LoginTemplate()))
	if err != nil {
		return err
	}

	rtcEngine, err := rtc.NewEngine(cfg.WebRTC)
	if err != nil {
		return err
	}
	defer func() { _ = rtcEngine.Close() }()

	ptzMgr := ptz.NewManager(cfg.Cameras)

	streamHub := hub.New(cfg.Cameras, hub.WithClock(clk))
	defer func() { _ = streamHub.Close() }()

	discoverer := tplinkhttp.NewClient(cfg.Cameras, tplinkhttp.WithClock(clk))

	playbackMgr := playback.NewManager(cfg.Cameras, playback.WithClock(clk))
	defer func() { _ = playbackMgr.Close() }()

	recMgr, err := recorder.NewManager(
		recorder.WithClock(clk),
		recorder.WithMaxDuration(cfg.Recording.MaxDuration),
		recorder.WithFileTTL(cfg.Recording.FileTTL),
		recorder.WithDir(cfg.Recording.Dir),
		recorder.WithLogger(logger),
	)
	if err != nil {
		return err
	}
	defer func() { _ = recMgr.Close() }()

	srv, err := server.New(
		cfg,
		guard,
		streamHub,
		rtcEngine,
		ptzMgr,
		discoverer,
		playbackMgr,
		server.WithLogger(logger),
		server.WithClock(clk),
		server.WithRecorder(recMgr),
		server.WithLensMask(discoverer),
	)
	if err != nil {
		return err
	}
	if err := srv.Start(); err != nil {
		return err
	}

	webrtcMode := cfg.WebRTC.Listen
	if webrtcMode == "" {
		webrtcMode = "ephemeral"
	}
	attrs := []any{
		"cameras", len(cfg.Cameras),
		"auth_enabled", guard.Enabled(),
		"webrtc", webrtcMode,
	}
	if tcpAddr := srv.TCPAddr(); tcpAddr != "" {
		attrs = append(attrs, "http_tcp", tcpAddr)
	}
	if unixPath := srv.UnixPath(); unixPath != "" {
		attrs = append(attrs, "http_unix", unixPath, "unix_mode", cfg.HTTP.UnixMode.String())
	}
	logger.Info("tplink-rtc started", attrs...)

	var serveErr error
	select {
	case <-ctx.Done():
		if stopSignals != nil {
			stopSignals()
		}
		logger.Info("shutting down")
	case err := <-srv.Errors():
		if stopSignals != nil {
			stopSignals()
		}
		serveErr = err
		logger.Error("http listener failed", "err", err)
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	// Ordered teardown: HTTP/UDS listeners & WS sessions -> Recorder -> Hub & Playback TEARDOWN -> WebRTC muxes.
	srvErr := srv.Shutdown(shutdownCtx)
	recErr := recMgr.Close()
	hubErr := streamHub.Close()
	pbErr := playbackMgr.Close()
	rtcErr := rtcEngine.Close()

	return errors.Join(serveErr, srvErr, recErr, hubErr, pbErr, rtcErr)
}

func parseLogLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("invalid -log-level %q (expected debug, info, warn, or error)", raw)
	}
}
