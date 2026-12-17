// Command seed populates reference tables (Wordle English dictionary and ITB
// Edunex student directory) on demand without starting the WhatsApp bot.
// Usage: seed <wordle|students> [flags]
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/joho/godotenv"

	"kano/internal/feature/academic"
	"kano/internal/feature/wordle"
	"kano/internal/platform"
	"kano/internal/store"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "seed: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("penggunaan: seed <wordle|students> [flags]")
	}

	sub := strings.ToLower(strings.TrimSpace(args[0]))
	switch sub {
	case "wordle":
		return runWordle(args[1:])
	case "students":
		return runStudents(args[1:])
	case "-h", "--help", "help":
		fmt.Fprintln(os.Stdout, "Penggunaan: seed <wordle|students> [flags]")
		fmt.Fprintln(os.Stdout, "  wordle    Isi tabel wordle_words dari WordFinderAPI atau file lokal")
		fmt.Fprintln(os.Stdout, "  students  Sinkronkan tabel students dari Edunex (memerlukan EDUNEX_TOKEN)")
		return nil
	default:
		return fmt.Errorf("subperintah tidak dikenal %q (gunakan: wordle, students)", args[0])
	}
}

func runWordle(args []string) error {
	fs := flag.NewFlagSet("seed wordle", flag.ContinueOnError)
	dict := fs.String("dict", "", "kamus WordFinderAPI untuk pass kata umum (kosong = default otcwl)")
	targetsOnly := fs.Bool("targets-only", false, "hanya ambil daftar target Wordle (dictionary=wordle)")
	wordsFile := fs.String("words-file", "", "jalur file .txt/.json atau direktori .json lokal untuk kata umum (offline)")
	targetsFile := fs.String("targets-file", "", "jalur file .txt/.json atau direktori .json lokal untuk kata target (offline)")
	delay := fs.Duration("delay", wordle.DefaultSeedPageDelay, "jeda antar halaman permintaan WordFinderAPI")
	dryRun := fs.Bool("dry-run", false, "ambil dan validasi kata tanpa menulis ke database")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	_ = godotenv.Load()
	log := newSeedLogger()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()

	var db *store.DB
	if !*dryRun {
		cfg, err := platform.LoadConfig()
		if err != nil {
			return err
		}
		db, err = store.Connect(ctx, cfg.DatabaseURL, 2)
		if err != nil {
			return err
		}
		defer db.Close()
	}

	report, err := wordle.Seed(ctx, db, wordle.SeedOptions{
		Dictionary:  *dict,
		TargetsOnly: *targetsOnly,
		WordsFile:   *wordsFile,
		TargetsFile: *targetsFile,
		PageDelay:   *delay,
		DryRun:      *dryRun,
	}, log)
	if err != nil {
		return err
	}

	mode := "seeding"
	if *dryRun {
		mode = "dry-run"
	}
	fmt.Printf("Wordle %s selesai:\n", mode)
	fmt.Printf("  Kata umum diproses   : %d\n", report.FetchedAll)
	fmt.Printf("  Kata target diproses : %d\n", report.FetchedTargets)
	fmt.Printf("  Unik valid           : %d (target: %d)\n", report.UniqueWords, report.TargetWords)
	fmt.Printf("  Dilewati tidak valid : %d\n", report.SkippedInvalid)
	if !*dryRun {
		fmt.Printf("  Baris diperbarui     : %d\n", report.RowsChanged)
		fmt.Printf("  Total di DB (en)     : %d (target: %d)\n", report.TotalInDB, report.TargetsInDB)
	}
	return nil
}

func runStudents(args []string) error {
	fs := flag.NewFlagSet("seed students", flag.ContinueOnError)
	majorsFile := fs.String("majors-file", "", "file JSON opsional pemetaan kode 3-digit -> {major, faculty}")
	delay := fs.Duration("delay", academic.DefaultSyncPageDelay, "jeda antar halaman permintaan Edunex")
	dryRun := fs.Bool("dry-run", false, "ambil dan validasi data mahasiswa tanpa menulis ke database")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	_ = godotenv.Load()
	log := newSeedLogger()

	token := strings.TrimSpace(os.Getenv("EDUNEX_TOKEN"))
	if token == "" {
		return academic.ErrNoEdunexToken
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()

	var db *store.DB
	if !*dryRun {
		cfg, err := platform.LoadConfig()
		if err != nil {
			return err
		}
		db, err = store.Connect(ctx, cfg.DatabaseURL, 2)
		if err != nil {
			return err
		}
		defer db.Close()
	}

	syncer := academic.NewStudentSyncer(db, academic.StudentSyncOptions{
		Token:      token,
		MajorsFile: *majorsFile,
		PageDelay:  *delay,
		DryRun:     *dryRun,
	}, log)

	report, err := syncer.Sync(ctx)
	if err != nil {
		return err
	}

	mode := "sinkronisasi"
	if *dryRun {
		mode = "dry-run"
	}
	fmt.Printf("Mahasiswa Edunex %s selesai (%s):\n", mode, report.Duration.Round(time.Millisecond))
	fmt.Printf("  Halaman diambil      : %d\n", report.PagesFetched)
	fmt.Printf("  Total user dipindai  : %d\n", report.UsersSeen)
	fmt.Printf("  Mahasiswa valid      : %d\n", report.ValidRows)
	if !*dryRun {
		fmt.Printf("  Baris diperbarui     : %d (tidak berubah: %d)\n", report.RowsChanged, report.Unchanged)
	}
	fmt.Printf("  Dilewati             : non-NIM=%d, non-student=%d, terhapus=%d, tidak-valid=%d, konflik-NIM=%d\n",
		report.SkippedNonNIM, report.SkippedNonStudent, report.SkippedDeleted, report.SkippedInvalid, report.SkippedNIMConflict)
	if len(report.UnknownMajorCodes) > 0 {
		fmt.Printf("  Kode jurusan asing   : %s\n", formatCodeCounts(report.UnknownMajorCodes))
	}
	if len(report.UnknownFacultyCodes) > 0 {
		fmt.Printf("  Kode fakultas asing  : %s\n", formatCodeCounts(report.UnknownFacultyCodes))
	}
	return nil
}

func newSeedLogger() *slog.Logger {
	level := slog.LevelInfo
	if strings.EqualFold(strings.TrimSpace(os.Getenv("LOG_LEVEL")), "debug") {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
}

func formatCodeCounts(counts map[string]int) string {
	codes := make([]string, 0, len(counts))
	for k := range counts {
		codes = append(codes, k)
	}
	sort.Strings(codes)
	parts := make([]string, len(codes))
	for i, code := range codes {
		parts[i] = fmt.Sprintf("%s (%d)", code, counts[code])
	}
	return strings.Join(parts, ", ")
}
