// Command bot runs the Kano WhatsApp bot, connecting WhatsApp (whatsmeow),
// PostgreSQL (single shared pgxpool), all vertical-slice features, and the
// ITB SIX cron scheduler with ordered graceful shutdown.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store/sqlstore"
	waLog "go.mau.fi/whatsmeow/util/log"

	"kano/internal/bot"
	"kano/internal/feature/academic"
	"kano/internal/feature/identity"
	"kano/internal/feature/sawit"
	"kano/internal/feature/six"
	"kano/internal/feature/sticker"
	updaterfeat "kano/internal/feature/updater"
	"kano/internal/feature/utility"
	"kano/internal/feature/viewonce"
	"kano/internal/feature/wordle"
	"kano/internal/platform"
	"kano/internal/store"
	"kano/internal/wa"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "bot error: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := platform.LoadConfig()
	if err != nil {
		return fmt.Errorf("muat konfigurasi: %w", err)
	}

	log := platform.NewLogger(cfg)
	log.Info("memulai bot Kano", "owner_only", cfg.OwnerOnlyMode, "dump_events", cfg.DumpEvents)

	rootCtx, cancelRoot := context.WithCancel(context.Background())
	defer cancelRoot()

	db, err := store.Connect(rootCtx, cfg.DatabaseURL, cfg.DBMaxConns)
	if err != nil {
		return fmt.Errorf("koneksi database: %w", err)
	}
	defer db.Close()

	// Share the same bounded pgxpool with whatsmeow's sqlstore instead of
	// opening a second connection pool via lib/pq.
	waSQLDB := db.StdDB()
	defer waSQLDB.Close()

	container := sqlstore.NewWithDB(waSQLDB, "postgres", waLog.Stdout("WA-DB", "WARN", true))
	if err := container.Upgrade(rootCtx); err != nil {
		return fmt.Errorf("upgrade skema whatsmeow: %w", err)
	}

	deviceStore, err := container.GetFirstDevice(rootCtx)
	if err != nil {
		return fmt.Errorf("ambil perangkat whatsmeow: %w", err)
	}

	rawClient := whatsmeow.NewClient(deviceStore, waLog.Stdout("WA-Client", "ERROR", true))
	waClient := wa.NewClient(rawClient, log)

	idSvc := identity.New(db, waClient, log)
	botRouter := bot.NewRouter(cfg, waClient, idSvc, log)

	// Register all feature commands and reaction handlers.
	idSvc.RegisterCommands(botRouter)
	utility.Register(botRouter, db, idSvc)
	viewonce.New(db).Register(botRouter)
	sticker.New(cfg.FFmpegPath, cfg.FFprobePath).Register(botRouter)
	sawit.New(db).Register(botRouter)
	wordle.New(db).Register(botRouter)
	acadFeat := academic.New(db, waClient, cfg.OwnerJID, cfg.PddiktiKey, cfg.PddiktiIV, cfg.EdunexToken, log)
	acadFeat.Register(botRouter)

	sixFeat := six.New(db, waClient, cfg.OwnerJID, log)
	sixFeat.Register(botRouter)
	if err := sixFeat.Service().Fetcher().SeedCookieIfEmpty(rootCtx, cfg.SixCookie); err != nil {
		log.Warn("gagal menyimpan SIX_COOKIE awal ke app_state", "err", err)
	}
	updaterFeat := updaterfeat.New(db, waClient, cfg.OwnerJID, cfg.UpdaterSocket, cfg.UpdaterToken, rootCtx, log)
	updaterFeat.Register(botRouter)

	eventRouter := wa.NewEventRouter(rootCtx, waClient, log, cfg.MaxConcurrentEvents, cfg.DumpEvents)
	eventRouter.OnMessage(botRouter.HandleMessage)
	idSvc.RegisterEvents(eventRouter)
	eventRouter.OnConnected(updaterFeat.NotifyPendingUpdate)
	rawClient.AddEventHandler(eventRouter.Handle)

	sched := platform.NewScheduler(rootCtx, log)
	if err := sixFeat.Scheduler().RegisterJobs(sched, cfg.SixSyncCron); err != nil {
		return fmt.Errorf("daftarkan cron SIX: %w", err)
	}
	if err := acadFeat.RegisterJobs(sched, cfg.EdunexSyncCron); err != nil {
		return fmt.Errorf("daftarkan cron sinkronisasi mahasiswa: %w", err)
	}

	if err := waClient.ConnectOrLogin(rootCtx); err != nil {
		return fmt.Errorf("koneksi WhatsApp: %w", err)
	}

	sched.Start()
	log.Info("bot Kano siap menerima pesan")

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	sig := <-sigCh
	log.Info("menerima sinyal berhenti, memulai graceful shutdown", "signal", sig.String())

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelShutdown()

	sched.Stop(shutdownCtx)
	cancelRoot()
	waClient.Disconnect()
	eventRouter.Shutdown(shutdownCtx)

	log.Info("bot Kano berhenti dengan bersih")
	return nil
}
