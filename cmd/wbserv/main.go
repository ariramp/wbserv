// Command wbserv keeps stocks of a Wildberries FBS warehouse in sync with
// the warehouse program's export (stocks.csv).
//
//	wbserv              run forever: a pass every SYNC_INTERVAL, status page on HTTP_ADDR
//	wbserv -once        one pass, print the result and exit
//	wbserv -once -confirm   the same, approving a mass change held back by the guard
//	wbserv -dry-run     compute what would be sent, send nothing
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // TZ=Europe/Moscow works in any container

	"github.com/ariramp/wbserv/internal/config"
	"github.com/ariramp/wbserv/internal/logx"
	"github.com/ariramp/wbserv/internal/notify"
	"github.com/ariramp/wbserv/internal/status"
	"github.com/ariramp/wbserv/internal/syncer"
	"github.com/ariramp/wbserv/internal/wb"
)

// Exit codes of -once.
const (
	exitOK      = 0 // pass done (individual sizes may still have failed: see the output)
	exitError   = 1 // configuration or WB error
	exitConfirm = 2 // mass change held back: run again with -confirm
	exitFile    = 3 // stocks file missing/empty/broken: WB was not touched
)

func main() { os.Exit(run()) }

func run() int {
	once := flag.Bool("once", false, "сделать один проход и выйти")
	confirm := flag.Bool("confirm", false, "подтвердить массовое изменение, которое задержала защита")
	dryRun := flag.Bool("dry-run", false, "только посчитать изменения, ничего не отправлять")
	envFile := flag.String("env", ".env", "файл с настройками KEY=VALUE (переменные окружения важнее)")
	flag.Parse()

	if err := config.LoadDotEnv(*envFile); err != nil {
		fmt.Fprintln(os.Stderr, "ошибка в", *envFile+":", err)
		return exitError
	}
	if *dryRun {
		os.Setenv("DRY_RUN", "true")
	}
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "Ошибка настроек:\n  "+strings.ReplaceAll(err.Error(), "\n", "\n  "))
		fmt.Fprintln(os.Stderr, "Пример настроек — в .env.example.")
		return exitError
	}

	appLog, httpLog, closeLogs, err := setupLogs(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "логи:", err)
		return exitError
	}
	defer closeLogs()

	client, err := wb.New(wb.Options{
		Token: cfg.Token, ContentURL: cfg.ContentURL, MarketplaceURL: cfg.MarketplaceURL, CommonURL: cfg.CommonURL,
		MinInterval: cfg.MinRequestInterval, MaxRetries: cfg.MaxRetries, AllowedWarehouse: cfg.WarehouseID,
		HTTPLog: httpLog,
	})
	if err != nil {
		appLog.Error("клиент WB", "error", err)
		return exitError
	}

	notifiers := []notify.Notifier{notify.Log{L: appLog}}
	if cfg.TelegramToken != "" {
		notifiers = append(notifiers, notify.Telegram{Token: cfg.TelegramToken, ChatID: cfg.TelegramChatID})
	}
	store := status.NewStore(status.Info{WarehouseID: cfg.WarehouseID, StocksFile: cfg.StocksFile,
		Interval: cfg.Interval, DryRun: cfg.DryRun})
	s := syncer.New(syncer.Options{
		WarehouseID: cfg.WarehouseID, StocksFile: cfg.StocksFile,
		FilePolicy: cfg.FilePolicy, MultiBarcode: cfg.MultiBarcode, Settle: cfg.FileSettle,
		BatchSize: cfg.BatchSize, Verify: cfg.Verify, DryRun: cfg.DryRun,
		CatalogRefresh: cfg.CatalogRefresh, ReconcileInterval: cfg.ReconcileInterval,
		StaleAfter: cfg.StaleAfter, MinRowsShare: cfg.MinRowsShare,
		GuardMaxChangeShare: cfg.GuardMaxChangeShare, GuardMaxZeroShare: cfg.GuardMaxZeroShare,
		GuardMinItems: cfg.GuardMinItems, BisectBudget: cfg.BisectBudget, PassTimeout: cfg.PassTimeout,
	}, client, store, notify.Multi{List: notifiers, Log: appLog}, appLog)
	if *confirm {
		s.Confirm()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	appLog.Info("wbserv запущен", "once", *once, "dry_run", cfg.DryRun, "warehouse", cfg.WarehouseID,
		"file", cfg.StocksFile, "interval", cfg.Interval.String())

	if *once {
		rep := s.RunPass(ctx)
		printReport(os.Stdout, rep)
		switch rep.Outcome {
		case status.OutcomeOK, status.OutcomePartial, status.OutcomeDryRun:
			return exitOK
		case status.OutcomeConfirm:
			return exitConfirm
		case status.OutcomeFile:
			return exitFile
		}
		return exitError
	}

	srv := &http.Server{Addr: cfg.HTTPAddr, ReadHeaderTimeout: 10 * time.Second,
		Handler: status.Handler(store, status.Actions{
			Confirm: func() { s.Confirm(); s.Trigger() },
			RunNow:  s.Trigger,
		})}
	go func() {
		appLog.Info("страница статуса", "url", "http://"+cfg.HTTPAddr+"/")
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			appLog.Error("страница статуса не запустилась", "error", err)
		}
	}()
	s.Run(ctx, cfg.Interval)

	shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shCtx)
	appLog.Info("wbserv остановлен")
	return exitOK
}

func setupLogs(cfg *config.Config) (app, httpLog *slog.Logger, closeFn func(), err error) {
	level := slog.LevelInfo
	if strings.EqualFold(cfg.LogLevel, "debug") {
		level = slog.LevelDebug
	}
	appFile, err := logx.NewRotating(filepath.Join(cfg.LogDir, "app.log"), int64(cfg.LogMaxMB)<<20, cfg.LogKeep)
	if err != nil {
		return nil, nil, nil, err
	}
	httpFile, err := logx.NewRotating(filepath.Join(cfg.LogDir, "http.log"), int64(cfg.LogMaxMB)<<20, cfg.LogKeep)
	if err != nil {
		appFile.Close()
		return nil, nil, nil, err
	}
	app = slog.New(slog.NewJSONHandler(io.MultiWriter(os.Stderr, appFile), &slog.HandlerOptions{Level: level}))
	httpLog = slog.New(slog.NewJSONHandler(httpFile, nil))
	return app, httpLog, func() { appFile.Close(); httpFile.Close() }, nil
}

func printReport(w io.Writer, r *status.Report) {
	labels := map[string]string{
		status.OutcomeOK: "успешно", status.OutcomePartial: "частично (есть ошибки)",
		status.OutcomeFile: "файл недоступен — WB не трогали", status.OutcomeConfirm: "ждёт подтверждения",
		status.OutcomeDryRun: "пробный режим", status.OutcomeWB: "ошибка WB",
	}
	fmt.Fprintf(w, "\nПроход: %s", labels[r.Outcome])
	if r.Mode != "" {
		fmt.Fprintf(w, " (%s)", map[string]string{"reconcile": "сверка с WB", "incremental": "только изменения"}[r.Mode])
	}
	fmt.Fprintf(w, ", %.1f с, запросов к WB: %d\n", r.Duration().Seconds(), r.Counts.Requests)
	if r.Message != "" {
		fmt.Fprintln(w, r.Message)
	}
	if r.File != nil {
		fmt.Fprintf(w, "Файл: %s — %d строк, изменён %s\n", r.File.Path, r.File.Rows, r.File.ModTime.Format("02.01.2006 15:04:05"))
	}
	c := r.Counts
	if r.File != nil && r.Outcome != status.OutcomeWB {
		fmt.Fprintf(w, "Размеров под управлением: %d; отличались от WB: %d; обновлено и проверено: %d; не прошли: %d; отложены: %d; ошибка в файле: %d\n",
			c.Managed, c.Planned, c.Updated, c.Failed, c.NotSent, c.Skipped)
		fmt.Fprintf(w, "Баркодов файла нет на WB: %d; на складе WB, но нет в файле (не трогаем): %d\n", c.NotOnWB, c.NotInFile)
	}
	if p := r.Plan; p != nil {
		fmt.Fprintf(w, "План: изменить %d из %d размеров, обнулить %d.\n", p.Changes, p.Managed, p.Zeroing)
		if r.Outcome == status.OutcomeConfirm {
			fmt.Fprintln(w, "Чтобы отправить, запустите ещё раз с флагом -confirm (например: docker compose run --rm wbserv -once -confirm).")
		}
	}
	shown := 0
	for _, sev := range []string{status.SevError, status.SevWarning} {
		for _, i := range r.IssuesBy(sev) {
			if shown == 0 {
				fmt.Fprintln(w, "\nПроблемы по товарам:")
			}
			if shown == 40 {
				fmt.Fprintln(w, "  … полный список — на странице статуса и в logs/app.log")
				return
			}
			shown++
			mark := map[string]string{status.SevError: "НЕ ОБНОВЛЁН", status.SevWarning: "поправка  "}[sev]
			fmt.Fprintf(w, "  %s  %-14s %-10s %-4s %s\n", mark, i.Barcode, i.VendorCode, i.Size, i.Reason)
		}
	}
}
