package wordle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"kano/internal/bot"
	"kano/internal/platform"
	"kano/internal/store"
)

const (
	wordleLang     = "en"
	wordleWordLen  = 5
	wordleMaxTries = 6
	dictAPIBaseURL = "https://dict-api.com/api/od/"
	dictMaxBytes   = 1 << 20
)

var (
	ErrNoWordleWords = errors.New("tabel wordle_words belum memiliki kata")
	ErrDictOutage    = errors.New("layanan kamus tidak dapat dihubungi")
)

// Feature owns the .wordle command and English dictionary verification.
type Feature struct {
	db   *store.DB
	http *http.Client
}

func New(db *store.DB) *Feature {
	return &Feature{
		db:   db,
		http: platform.NewHTTPClient(10 * time.Second),
	}
}

// Register attaches .wordle to r.
func (f *Feature) Register(r *bot.Router) {
	r.RegisterCommand(bot.Command{
		Name:         "wordle",
		Aliases:      []string{"worlde", "w"},
		Category:     "Game",
		Summary:      "Main tebak kata 5 huruf harian (Bahasa Inggris)",
		Usage:        "{prefix}wordle [tebakan_5_huruf]",
		Description:  "Tebak kata rahasia bahasa Inggris sepanjang 5 huruf dalam maksimal 6 percobaan. Kata baru direset setiap hari pukul 00:00 WIB.\n• Hijau: huruf benar di posisi yang tepat\n• Kuning: huruf ada di kata rahasia, posisi salah\n• Abu-abu: huruf tidak ada di kata rahasia",
		Scope:        bot.ScopeAny,
		Access:       bot.AccessAll,
		RequireGames: true,
		Run:          f.handleWordle,
	})
}

func (f *Feature) handleWordle(ctx context.Context, c *bot.Context) error {
	ct, err := c.Contact(ctx)
	if err != nil {
		return err
	}

	now := time.Now()
	today := platform.TodayDate(now)
	waitStr := platform.FormatUntilMidnight(now)

	game, err := f.getOrCreateDailyGame(ctx, ct.ID, today)
	if err != nil {
		if errors.Is(err, ErrNoWordleWords) {
			_, _ = c.QuoteReply(ctx, "Daftar kata Wordle belum diisi di database. Hubungi pemilik bot.")
			return nil
		}
		return err
	}

	target := strings.ToUpper(game.TargetWord)
	guesses := game.Guesses
	caption := ""

	wonAlready := len(guesses) > 0 && strings.EqualFold(guesses[len(guesses)-1], target)
	switch {
	case wonAlready:
		caption = fmt.Sprintf("Wordle hari ini sudah benar (*%s*). Tunggu kata baru dalam *%s*.", target, waitStr)
	case len(guesses) >= wordleMaxTries:
		caption = fmt.Sprintf("Kesempatan hari ini sudah habis. Jawabannya adalah *%s*. Tunggu *%s* lagi.", target, waitStr)
	case len(c.Cmd.Args) == 0:
		if len(guesses) == 0 {
			caption = fmt.Sprintf("Kirim `%s%s <tebakan>` untuk mulai menebak kata hari ini!", c.Cmd.Prefix, c.Cmd.Name)
		} else {
			caption = fmt.Sprintf("Kirim `%s%s <tebakan>` untuk melanjutkan tebakanmu (%d/%d).", c.Cmd.Prefix, c.Cmd.Name, len(guesses), wordleMaxTries)
		}
	default:
		guess := strings.ToUpper(filterASCIIAlpha(c.Cmd.Args[0]))
		if len(guess) > wordleWordLen {
			guess = guess[:wordleWordLen]
		}
		if len(guess) < wordleWordLen {
			_, err = c.QuoteReply(ctx, "Kata tebakan harus terdiri dari minimal 5 huruf (A-Z).")
			return err
		}

		// Validate the word against DB + dictionary OUTSIDE the row lock so
		// external HTTP latency never holds a Postgres FOR UPDATE lock.
		valid, err := f.ensureWordExists(ctx, guess)
		if err != nil {
			if errors.Is(err, ErrDictOutage) {
				_, _ = c.QuoteReply(ctx, "Gagal menghubungi kamus online untuk memverifikasi kata. Silakan coba lagi nanti.")
				return nil
			}
			return err
		}
		if !valid {
			_, err = c.QuoteReplyf(ctx, "Kata *%s* tidak ditemukan di kamus bahasa Inggris.", guess)
			return err
		}

		var status string
		guesses, status, err = f.submitGuessTx(ctx, ct.ID, today, guess)
		if err != nil {
			return err
		}
		switch status {
		case "already_won":
			caption = fmt.Sprintf("Wordle hari ini sudah benar (*%s*). Tunggu kata baru dalam *%s*.", target, waitStr)
		case "already_over":
			caption = fmt.Sprintf("Kesempatan hari ini sudah habis. Jawabannya adalah *%s*.", target)
		case "won_1":
			caption = "Luar biasa! Benar hanya dalam 1 tebakan!"
		case "won_6":
			caption = "Fiuuh, pas di percobaan terakhir dan akhirnya benar!"
		case "won":
			caption = fmt.Sprintf("Selamat! Tebakanmu benar dalam %d/%d percobaan.", len(guesses), wordleMaxTries)
		case "lost":
			caption = fmt.Sprintf("Yah, kesempatan habis! Jawabannya adalah *%s*.", target)
		default:
			caption = fmt.Sprintf("Belum tepat, coba lagi (%d/%d).", len(guesses), wordleMaxTries)
		}
	}

	imgBytes, err := RenderBoard(target, guesses)
	if err != nil {
		return err
	}
	_, err = c.ReplyImage(ctx, imgBytes, "image/jpeg", caption)
	return err
}

func (f *Feature) getOrCreateDailyGame(ctx context.Context, contactID int64, playDate time.Time) (store.GetWordleGameRow, error) {
	game, err := f.db.Queries.GetWordleGame(ctx, store.GetWordleGameParams{
		ContactID: contactID,
		PlayDate:  playDate,
	})
	if err == nil {
		return game, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return store.GetWordleGameRow{}, err
	}

	wordRow, err := f.db.Queries.PickRandomWordleTarget(ctx, wordleLang)
	if errors.Is(err, pgx.ErrNoRows) {
		wordRow, err = f.db.Queries.PickAnyRandomWordleWord(ctx, wordleLang)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return store.GetWordleGameRow{}, ErrNoWordleWords
	}
	if err != nil {
		return store.GetWordleGameRow{}, err
	}

	if err := f.db.Queries.InsertWordleGame(ctx, store.InsertWordleGameParams{
		ContactID: contactID,
		WordID:    wordRow.ID,
		PlayDate:  playDate,
	}); err != nil {
		return store.GetWordleGameRow{}, err
	}

	return f.db.Queries.GetWordleGame(ctx, store.GetWordleGameParams{
		ContactID: contactID,
		PlayDate:  playDate,
	})
}

func (f *Feature) submitGuessTx(ctx context.Context, contactID int64, playDate time.Time, guess string) ([]string, string, error) {
	var (
		guesses []string
		status  string
	)
	err := f.db.WithTx(ctx, func(q *store.Queries) error {
		game, err := q.GetWordleGameForUpdate(ctx, store.GetWordleGameForUpdateParams{
			ContactID: contactID,
			PlayDate:  playDate,
		})
		if err != nil {
			return err
		}
		target := strings.ToUpper(game.TargetWord)
		guesses = game.Guesses

		if len(guesses) > 0 && strings.EqualFold(guesses[len(guesses)-1], target) {
			status = "already_won"
			return nil
		}
		if len(guesses) >= wordleMaxTries {
			status = "already_over"
			return nil
		}

		updated, err := q.AppendWordleGuess(ctx, store.AppendWordleGuessParams{
			ID:      game.ID,
			Column2: guess,
		})
		if err != nil {
			return err
		}
		guesses = updated.Guesses

		if guess == target {
			switch len(guesses) {
			case 1:
				status = "won_1"
			case wordleMaxTries:
				status = "won_6"
			default:
				status = "won"
			}
		} else if len(guesses) >= wordleMaxTries {
			status = "lost"
		} else {
			status = "continue"
		}
		return nil
	})
	return guesses, status, err
}

func (f *Feature) ensureWordExists(ctx context.Context, word string) (bool, error) {
	_, err := f.db.Queries.FindWordleWordByUpper(ctx, store.FindWordleWordByUpperParams{
		Upper: word,
		Lang:  wordleLang,
	})
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}

	found, err := f.lookupDictionary(ctx, strings.ToLower(word))
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}

	_ = f.db.Queries.InsertWordleWord(ctx, store.InsertWordleWordParams{
		Word:     strings.ToUpper(word),
		Points:   CalculateWordPoints(word),
		Lang:     wordleLang,
		IsTarget: false,
	})
	return true, nil
}

func (f *Feature) lookupDictionary(ctx context.Context, word string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dictAPIBaseURL+url.PathEscape(word), nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", platform.UserAgent)

	resp, err := f.http.Do(req)
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrDictOutage, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("%w: HTTP %s", ErrDictOutage, resp.Status)
	}

	body, err := platform.ReadLimited(resp.Body, dictMaxBytes)
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrDictOutage, err)
	}
	var payload struct {
		Results []json.RawMessage `json:"results"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return false, fmt.Errorf("%w: %v", ErrDictOutage, err)
	}
	return len(payload.Results) > 0, nil
}

func filterASCIIAlpha(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := range len(s) {
		ch := s[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') {
			b.WriteByte(ch)
		}
	}
	return b.String()
}
