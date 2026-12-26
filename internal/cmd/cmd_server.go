package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/kellegous/glue/build"
	"github.com/kellegous/glue/devmode"
	"github.com/kellegous/glue/fn"
	slogging "github.com/kellegous/glue/logging/slog"
	"github.com/kellegous/glue/logging/slog/yarder"
	"github.com/kellegous/poop"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"miniflux.app/v2/client"

	"github.com/kellegous/reader"

	"github.com/kellegous/reader/internal/config"
	"github.com/kellegous/reader/internal/miniflux"
	"github.com/kellegous/reader/internal/postgres"
	"github.com/kellegous/reader/internal/ui"
	"github.com/kellegous/reader/internal/web"
)

const (
	backendAddr     = "127.0.0.1:9090"
	authProxyHeader = "X-Reader-User"
)

type serverFlags struct {
	ConfigFile string
	Debug      bool
	DevMode    devmode.Flag
	Logging    *slogging.Sinks
}

func (f *serverFlags) Register(fs *pflag.FlagSet) {
	fs.StringVar(
		&f.ConfigFile,
		"config-file",
		"reader.yaml",
		"Path to the config file")
	fs.BoolVar(
		&f.Debug,
		"debug",
		false,
		"Enable debug logging")
	fs.Var(
		&f.DevMode,
		"dev-mode",
		"Enable dev mode (HMR loading in ui)")
	fs.Var(f.Logging, "log.to", "logging: add a logging sink.")
}

func serverCmd() *cobra.Command {
	flags := serverFlags{
		Logging: slogging.NewSinks(),
	}

	cmd := &cobra.Command{
		Use:   "server",
		Short: "Start the reader server",
		Run: func(cmd *cobra.Command, args []string) {
			if err := runServer(cmd, &flags); err != nil {
				poop.HitFan(err)
			}
		},
	}

	flags.Register(cmd.Flags())

	return cmd
}

func runServer(cmd *cobra.Command, flags *serverFlags) (err error) {
	sr := slogging.NewSinkRegistry()
	if err := yarder.Register(sr, yarder.WithApp("reader")); err != nil {
		return poop.Chain(err)
	}

	lg, syncLogs, err := slogging.Setup(flags.Logging.Get(), slogging.WithSinkRegistry(sr))
	if err != nil {
		return poop.Chain(err)
	}
	defer fn.WithAbandon(syncLogs)

	var cfg config.Info
	if err := cfg.ReadFile(flags.ConfigFile); err != nil {
		return poop.Chain(err)
	}

	ctx, done := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer done()
	ctx = slogging.With(ctx, lg)

	pg, err := ensurePostgresReady(ctx, &cfg.Postgres)
	if err != nil {
		return poop.Chain(err)
	}
	defer func() {
		_ = pg.Stop(context.Background())
	}()

	mf, err := startMiniflux(
		ctx,
		fmt.Sprintf("https://%s/", cfg.Web.Hostname),
		&cfg,
		flags.Debug)
	if err != nil {
		return poop.Chain(err)
	}
	defer fn.WithAbandon(mf.Stop)

	{
		bs := build.ReadSummary()
		lg.InfoContext(ctx, "reader started",
			slog.String("sha", bs.SHA),
			slog.String("name", bs.Name),
			slog.Int("postgres.pid", pg.GetPid()),
			slog.String("postgress.data-dir", cfg.Postgres.DataDir),
			slog.Int("miniflux.pid", mf.GetPid()))
	}

	ch := make(chan error, 1)

	go func() {
		ch <- poop.Chain(runWeb(ctx, flags, &cfg, mf))
	}()

	select {
	case <-ctx.Done():
	case err := <-ch:
		if err != nil {
			return poop.Chain(err)
		}
	}

	return nil
}

func ensurePostgresReady(
	ctx context.Context,
	cfg *config.Postgres,
) (*postgres.Server, error) {
	s, err := postgres.Start(ctx, cfg.DataDir)
	if err != nil {
		return nil, err
	}

	if err := s.EnsureDatabase(
		ctx,
		cfg.Database,
		cfg.Username,
		cfg.Password,
	); err != nil {
		_ = s.Stop(ctx)
		return nil, err
	}

	return s, nil
}

func startMiniflux(
	ctx context.Context,
	baseURL string,
	cfg *config.Info,
	debug bool,
) (*miniflux.Server, error) {
	opts := []miniflux.Option{
		miniflux.WithAdmin(
			cfg.Miniflux.AdminUsername,
			cfg.Miniflux.AdminPassword),
		miniflux.WithDatabase(
			cfg.Postgres.Database,
			cfg.Postgres.Username, cfg.Postgres.Password),
		miniflux.WithRunMigrations(true),
		miniflux.WithListenAddress(backendAddr),
		miniflux.WithBaseURL(baseURL),
		miniflux.WithDebugLogging(debug),
	}

	if cfg.Miniflux.AutoLoginAs != "" {
		opts = append(
			opts, miniflux.WithAuthProxy(
				authProxyHeader,
				true,
				[]string{cfg.Miniflux.AutoLoginAs}))
	}

	s, err := miniflux.Start(ctx, opts...)
	if err != nil {
		return nil, poop.Chain(err)
	}

	if err := s.WaitForReady(ctx, time.Minute); err != nil {
		return nil, poop.Chain(err)
	}

	return s, nil
}

func runWeb(
	ctx context.Context,
	flags *serverFlags,
	cfg *config.Info,
	mf *miniflux.Server,
) (err error) {
	l, err := net.Listen("tcp", cfg.Web.Addr)
	if err != nil {
		return poop.Chain(err)
	}
	defer fn.WithCare(l.Close, &err)

	assets, err := flags.DevMode.GetAssets(
		ctx,
		cfg.Web.Addr,
		devmode.WithViteOptions(devmode.UseBun()),
	).OrElse(func() (http.Handler, error) {
		a, err := ui.Assets()
		if err != nil {
			return nil, err
		}
		return http.StripPrefix("/ui/", a), nil
	}).Build()
	if err != nil {
		return poop.Chain(err)
	}

	var mfc *client.Client
	headers := map[string]string{}
	if l := cfg.Miniflux.AutoLoginAs; l != "" {
		headers[authProxyHeader] = l

		key, err := mf.ProvisionUser(ctx, l)
		if err != nil {
			return poop.Chain(err)
		}
		mfc = mf.Client(client.WithAPIKey(key.Token))
	} else {
		mfc = mf.Client()
	}

	return web.Serve(ctx, l, mf, assets, headers, mfc, &reader.Config{
		Ollama: &reader.Config_Ollama{
			Url:   cfg.Ollama.URL,
			Model: cfg.Ollama.Model,
		},
	})
}
