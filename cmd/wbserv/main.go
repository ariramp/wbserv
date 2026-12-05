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
	"github.com/ariramp/wbserv/internal/marking"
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
		MinInterval: cfg.MinRequestInterval, MaxRetries: cfg.MaxRetries, AllowedWarehouses: cfg.WarehouseIDs(),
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
	note := notify.Multi{List: notifiers, Log: appLog}
	board := &status.Board{}
	var list []*syncer.Syncer
	for _, w := range cfg.Warehouses {
		store := status.NewStore(status.Info{WarehouseID: w.ID, Warehouse: w.Name, StocksFile: cfg.StocksFile,
			Interval: cfg.Interval, DryRun: cfg.DryRun})
		board.Stores = append(board.Stores, store)
		list = append(list, syncer.New(syncer.Options{
			WarehouseID: w.ID, WarehouseName: w.Name, StocksFile: cfg.StocksFile,
			FilePolicy: cfg.FilePolicy, MultiBarcode: cfg.MultiBarcode, Settle: cfg.FileSettle,
			BatchSize: cfg.BatchSize, Verify: cfg.Verify, DryRun: cfg.DryRun,
			CatalogRefresh: cfg.CatalogRefresh, ReconcileInterval: cfg.ReconcileInterval,
			StaleAfter: cfg.StaleAfter, MinRowsShare: cfg.MinRowsShare,
			GuardMaxChangeShare: cfg.GuardMaxChangeShare, GuardMaxZeroShare: cfg.GuardMaxZeroShare,
			GuardMinItems: cfg.GuardMinItems, BisectBudget: cfg.BisectBudget, PassTimeout: cfg.PassTimeout,
		}, client, store, note, appLog))
	}
	marker := marking.New(marking.Options{
		CodesFile: cfg.MarkingCodesFile, MarkedVendorCodes: cfg.MarkedVendorCodes, SupplyName: cfg.SupplyName,
		StateFile: cfg.StateFile, Warehouses: cfg.WarehouseIDs(), DryRun: cfg.DryRun,
	}, client, board, note, appLog)
	s := syncer.NewGroup(syncer.GroupOptions{StocksFile: cfg.StocksFile, Settle: cfg.FileSettle,
		FilePolicy: cfg.FilePolicy, OrdersLookback: cfg.OrdersLookback}, client, list, marker, appLog)
	if *confirm {
		s.Confirm()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	appLog.Info("wbserv запущен", "once", *once, "dry_run", cfg.DryRun, "warehouses", fmt.Sprint(cfg.Warehouses),
		"file", cfg.StocksFile, "interval", cfg.Interval.String())

	if *once {
		code := exitOK
		for _, rep := range s.RunPass(ctx) {
			printReport(os.Stdout, rep)
			switch rep.Outcome {
			case status.OutcomeOK, status.OutcomePartial, status.OutcomeDryRun:
			case status.OutcomeConfirm:
				code = max(code, exitConfirm)
			case status.OutcomeFile:
				code = max(code, exitFile)
			default:
				if code == exitOK {
					code = exitError
				}
			}
		}
		printMarking(os.Stdout, board.Marking())
		return code
	}

	srv := &http.Server{Addr: cfg.HTTPAddr, ReadHeaderTimeout: 10 * time.Second,
		Handler: status.Handler(board, status.Actions{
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
	wh := fmt.Sprint(r.WarehouseID)
	if r.Warehouse != "" {
		wh = r.Warehouse + " (" + wh + ")"
	}
	fmt.Fprintf(w, "\n=== Склад %s ===\nПроход: %s", wh, labels[r.Outcome])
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
		fmt.Fprintf(w, "Сборочные задания: активных (new/confirm) %d, отгруженных или отменённых %d; вычтено из файла %d шт., не вычтено %d (причины — в списке ниже)\n",
			c.ActiveOrders, c.OtherOrders, c.Reserved, c.NotReserved)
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

func printMarking(w io.Writer, r *status.MarkingReport) {
	if r == nil {
		return
	}
	fmt.Fprintln(w, "\n=== Маркировка (Честный знак) ===")
	if r.Message != "" {
		fmt.Fprintln(w, r.Message)
	}
	for _, s := range r.Supplies {
		fmt.Fprintf(w, "Поставка склада %d: %s %s\n", s.WarehouseID, s.ID, s.Note)
	}
	for _, o := range r.Orders {
		fmt.Fprintf(w, "  задание %d  склад %d  %-8s %-4s %-14s %-17s %s", o.OrderID, o.WarehouseID, o.Article, o.Size, o.Barcode, o.Status, o.Action)
		if o.Code != "" {
			fmt.Fprintf(w, "  код %s", o.Code)
		}
		if o.Error != "" {
			fmt.Fprintf(w, "  ОШИБКА: %s", o.Error)
		}
		fmt.Fprintln(w)
	}
	fmt.Fprintln(w, "Коды из файла:")
	for _, c := range r.Codes {
		fmt.Fprintf(w, "  строка %d  %-14s %-8s %-4s %s", c.Line, c.Barcode, c.Article, c.Size, c.State)
		if c.Error != "" {
			fmt.Fprintf(w, "  ОШИБКА: %s", c.Error)
		}
		fmt.Fprintln(w)
	}
	if len(r.Errors) > 0 {
		fmt.Fprintf(w, "Ошибок маркировки: %d (на странице статуса и в уведомлениях)\n", len(r.Errors))
	}
}
