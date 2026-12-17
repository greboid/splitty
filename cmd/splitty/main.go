// Command splitty is a self-hosted Splitwise alternative: groups,
// expenses in five split modes, settle-up payments, balances, an activity
// feed and LLM-powered receipt scanning.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/csmith/envflag/v2"
	"github.com/csmith/slogflags"

	"github.com/greboid/splitty/internal/activity"
	"github.com/greboid/splitty/internal/auth"
	"github.com/greboid/splitty/internal/config"
	"github.com/greboid/splitty/internal/database"
	"github.com/greboid/splitty/internal/expense"
	"github.com/greboid/splitty/internal/group"
	"github.com/greboid/splitty/internal/push"
	"github.com/greboid/splitty/internal/receipt"
	"github.com/greboid/splitty/internal/render"
	"github.com/greboid/splitty/internal/server"
	"github.com/greboid/splitty/internal/user"
	"github.com/greboid/splitty/internal/version"
	"github.com/greboid/splitty/web"
)

func main() {
	cfg := config.Register(flag.CommandLine)
	slogflags.Logger(slogflags.WithSetDefault(true))
	envflag.Parse()

	switch args := flag.Args(); {
	case len(args) == 0:
		if err := run(cfg); err != nil {
			slog.Error("shutting down", "error", err)
			os.Exit(1)
		}
	case len(args) == 2 && args[0] == "reset-password":
		if err := resetPassword(cfg, args[1]); err != nil {
			fmt.Fprintln(os.Stderr, "reset-password:", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintln(os.Stderr, "usage: splitty [flags] [reset-password EMAIL]")
		os.Exit(2)
	}
}

// openDatabase opens the configured database, migrated to the latest schema.
func openDatabase(cfg *config.Config) (*sql.DB, string, error) {
	driver, err := database.ResolveDriver(cfg.DBDriver, cfg.Database)
	if err != nil {
		return nil, "", err
	}
	// The SQLite file's parent directory must exist before it is opened; a
	// Postgres DSN is not a path.
	if driver == "sqlite" {
		if dir := filepath.Dir(cfg.Database); dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, "", err
			}
		}
	}
	db, err := database.Open(driver, cfg.Database)
	if err != nil {
		return nil, "", err
	}
	if err := database.Migrate(db, driver); err != nil {
		db.Close()
		return nil, "", err
	}
	return db, driver, nil
}

func run(cfg *config.Config) error {
	db, driver, err := openDatabase(cfg)
	if err != nil {
		return err
	}
	defer db.Close()

	// Templates: embedded, or the -static-dir sibling override in development.
	templateFS := web.Templates()
	if cfg.StaticDir != "" {
		templateFS = os.DirFS(filepath.Join(filepath.Dir(cfg.StaticDir), "templates"))
	}
	scanEnabled := cfg.ReceiptAPIURL != "" &&
		(cfg.ReceiptModel != "" || (cfg.ReceiptAPIWorkflow != "" &&
			(cfg.ReceiptAPIFormat == receipt.FormatGWTYPE2 || cfg.ReceiptAPIFormat == receipt.FormatGWTYPE3)))
	// go run doesn't stamp VCS info, so dev runs show "dev".
	appVersion := "dev"
	if v, ok := version.Get(); ok {
		appVersion = v.String()
	}
	r, err := render.New(templateFS, cfg.Currency, cfg.CurrencySymbol, scanEnabled, web.AssetVersion(), appVersion)
	if err != nil {
		return err
	}

	r.SecureCookies = cfg.CookieSecure

	users := user.NewStore(db)
	groups := group.NewStore(db)
	expenses := expense.NewStore(db)
	activityStore := activity.NewStore(db)
	sessions := &auth.SessionStore{DB: db, Lifetime: cfg.SessionLifetime, Secure: cfg.CookieSecure}
	invites := &auth.InviteStore{DB: db, Lifetime: cfg.InviteLifetime}

	authHandlers := &auth.Handlers{
		Users:    users,
		Sessions: sessions,
		Invites:  invites,
		Resets:   &auth.ResetStore{DB: db},
		Groups:   groups,
		Activity: activityStore,
		Render:   r,
	}
	groupHandlers := &group.Handlers{
		Store:    groups,
		Users:    users,
		Expenses: expenses,
		Activity: activityStore,
		Invites:  invites,
		Render:   r,
	}
	expenseHandlers := &expense.Handlers{
		Store:    expenses,
		Users:    users,
		Activity: activityStore,
		Render:   r,
	}
	activityHandlers := &activity.Handler{Store: activityStore, Render: r}

	var receiptHandlers *receipt.Handlers
	if scanEnabled {
		receiptClient := receipt.NewClient(cfg.ReceiptAPIURL, cfg.ReceiptAPIKey, cfg.ReceiptModel, cfg.ReceiptAPIFormat)
		receiptClient.Workflow = cfg.ReceiptAPIWorkflow
		receiptClient.Args = cfg.ReceiptAPIArgs
		receiptHandlers = &receipt.Handlers{
			Store:    receipt.NewStore(db),
			Client:   receiptClient,
			Expenses: expenses,
		}
		attrs := []any{"format", receiptClient.Format}
		if cfg.ReceiptModel != "" {
			attrs = append(attrs, "model", cfg.ReceiptModel)
		}
		if cfg.ReceiptAPIWorkflow != "" {
			attrs = append(attrs, "workflow", cfg.ReceiptAPIWorkflow)
		}
		slog.Info("receipt scanning enabled", attrs...)
	} else {
		// Serving previously-stored receipts still works even if scanning
		// is disabled now.
		receiptHandlers = &receipt.Handlers{Store: receipt.NewStore(db), Expenses: expenses}
	}

	var pushService *push.Service
	if cfg.APNsKey != "" {
		pushService, err = push.New(db, push.Config{
			Key:         cfg.APNsKey,
			KeyID:       cfg.APNsKeyID,
			TeamID:      cfg.APNsTeamID,
			Topic:       cfg.APNsTopic,
			Environment: cfg.APNsEnvironment,
		})
		if err != nil {
			return err
		}
		activityStore.OnAppend = pushService.Notify
		r.PushEnabled = true
		slog.Info("push notifications enabled", "topic", cfg.APNsTopic, "environment", cfg.APNsEnvironment)
	}

	srv := &server.Server{
		Cfg:       *cfg,
		Users:     users,
		Sessions:  sessions,
		AuthH:     authHandlers,
		Invites:   invites,
		Groups:    groups,
		GroupH:    groupHandlers,
		Expenses:  expenses,
		ExpenseH:  expenseHandlers,
		Activity:  activityStore,
		ActivityH: activityHandlers,
		Render:    r,
		ReceiptH:  receiptHandlers,
		Push:      pushService,
		Driver:    driver,
	}

	httpServer := &http.Server{
		Addr:              cfg.Listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		slog.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		httpServer.Shutdown(shutdownCtx)
	}()

	slog.Info("listening", "address", cfg.Listen, "currency", cfg.Currency, "driver", driver)
	if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
