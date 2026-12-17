// Package academic provides ITB student directory lookup (.nim) and PDDikti
// higher-education search (.pddikti).
package academic

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/whatsmeow/types"

	"kano/internal/bot"
	"kano/internal/platform"
	"kano/internal/store"
	"kano/internal/wa"
)

const (
	nimLength       = 8
	maxStudentShown = 100
)

// Feature owns .nim, .pddikti, and the scheduled Edunex student directory sync.
type Feature struct {
	db          *store.DB
	wa          *wa.Client
	ownerJID    types.JID
	http        *http.Client
	pddiktiKey  []byte
	pddiktiIV   []byte
	log         *slog.Logger
	studentSync *StudentSyncer
}

func New(db *store.DB, waClient *wa.Client, ownerJID types.JID, pddiktiKey, pddiktiIV []byte, edunexToken string, log *slog.Logger) *Feature {
	if log == nil {
		log = slog.Default()
	}
	return &Feature{
		db:         db,
		wa:         waClient,
		ownerJID:   ownerJID,
		http:       platform.NewHTTPClient(15 * time.Second),
		pddiktiKey: pddiktiKey,
		pddiktiIV:  pddiktiIV,
		log:        log.With("component", "academic"),
		studentSync: NewStudentSyncer(db, StudentSyncOptions{
			Token:     edunexToken,
			PageDelay: DefaultSyncPageDelay,
		}, log),
	}
}

// Register attaches .nim and .pddikti to r.
func (f *Feature) Register(r *bot.Router) {
	r.RegisterCommand(bot.Command{
		Name:        "nim",
		Category:    "Akademik",
		Summary:     "Cari mahasiswa ITB berdasarkan NIM, rentang NIM, atau nama",
		Usage:       "{prefix}nim <nim | awal-akhir | nama> ...",
		Description: "Mencari data mahasiswa ITB (maksimal 100 hasil).\n• NIM 8 digit: pencarian tepat (mis. `13524001`).\n• NIM < 8 digit: pencarian awalan (mis. `13524` -> `13524000-13524999`).\n• Rentang NIM: dipisah `-` (mis. `10124001-10124050` atau `10120-4`).\n• Teks non-angka: pencarian kemiripan nama (trigram).",
		Scope:       bot.ScopeAny,
		Access:      bot.AccessAll,
		Run:         f.handleNIM,
	})
	f.registerPddikti(r)
}

type nimSearchQuery struct {
	isNIM bool
	lower int32
	upper int32
	name  string
}

func (f *Feature) handleNIM(ctx context.Context, c *bot.Context) error {
	if len(c.Cmd.Args) == 0 {
		_, err := c.QuoteReplyf(ctx, "Masukkan NIM, rentang NIM, atau nama mahasiswa.\nContoh: `%snim 13524` atau `%snim Budi`", c.Cmd.Prefix, c.Cmd.Prefix)
		return err
	}

	queries := parseNIMQueries(c.Cmd.Args)
	if len(queries) == 0 {
		_, err := c.QuoteReply(ctx, "Argumen pencarian tidak valid.")
		return err
	}

	start := time.Now()
	seen := make(map[int32]struct{})
	results := make([]store.Student, 0, 32)
	addRows := func(rows []store.Student) {
		for _, s := range rows {
			if len(results) >= maxStudentShown {
				return
			}
			if _, ok := seen[s.ID]; ok {
				continue
			}
			seen[s.ID] = struct{}{}
			results = append(results, s)
		}
	}

	for _, q := range queries {
		if len(results) >= maxStudentShown {
			break
		}
		if q.isNIM {
			rows, err := f.db.Queries.SearchStudentsByNIMRange(ctx, store.SearchStudentsByNIMRangeParams{
				Nim:   q.lower,
				Nim_2: q.upper,
			})
			if err != nil {
				return err
			}
			addRows(rows)
		} else if name := strings.TrimSpace(q.name); name != "" {
			rows, err := f.db.Queries.SearchStudentsByNameSimilarity(ctx, name)
			if err != nil {
				return err
			}
			addRows(rows)
		}
	}

	elapsedMS := time.Since(start).Milliseconds()
	var b strings.Builder
	fmt.Fprintf(&b, "Ditemukan %d mahasiswa\nWaktu kueri: %d ms", len(results), elapsedMS)
	for _, s := range results {
		fmt.Fprintf(&b, "\n=====\nNama: %s\nNIM: %d\nProdi - Fakultas: %s - %s", s.Name, s.Nim, s.Major, s.Faculty)
	}
	_, err := c.QuoteReply(ctx, b.String())
	return err
}

func parseNIMQueries(args []string) []nimSearchQuery {
	var (
		queries   []nimSearchQuery
		nameParts []string
	)
	flushName := func() {
		if len(nameParts) == 0 {
			return
		}
		queries = append(queries, nimSearchQuery{
			isNIM: false,
			name:  strings.Join(nameParts, " "),
		})
		nameParts = nil
	}

	for _, arg := range args {
		if lower, upper, ok := findLowerUpperNIM(arg); ok {
			flushName()
			queries = append(queries, nimSearchQuery{isNIM: true, lower: lower, upper: upper})
			continue
		}
		if left, right, hasDash := strings.Cut(arg, "-"); hasDash && !strings.Contains(right, "-") {
			if lower, upper, ok := findLowerUpperNIM(left, right); ok {
				flushName()
				queries = append(queries, nimSearchQuery{isNIM: true, lower: lower, upper: upper})
				continue
			}
		}
		nameParts = append(nameParts, arg)
	}
	flushName()
	return queries
}

// findLowerUpperNIM converts a single NIM prefix (e.g. "9" -> [90000000, 99999999])
// or an explicit inclusive range (left, right) into 8-digit int32 bounds without
// integer overflow on all-9 prefixes or arbitrarily long digit strings.
func findLowerUpperNIM(left string, rightOpt ...string) (int32, int32, bool) {
	if !isPositiveDigits(left) {
		return 0, 0, false
	}
	if len(left) > nimLength {
		left = left[:nimLength]
	}

	if len(rightOpt) == 0 {
		lowerStr := left + strings.Repeat("0", nimLength-len(left))
		upperStr := left + strings.Repeat("9", nimLength-len(left))
		lower, err1 := strconv.ParseInt(lowerStr, 10, 32)
		upper, err2 := strconv.ParseInt(upperStr, 10, 32)
		if err1 != nil || err2 != nil || lower <= 0 {
			return 0, 0, false
		}
		return int32(lower), int32(upper), true
	}

	right := rightOpt[0]
	if !isPositiveDigits(right) {
		return 0, 0, false
	}
	if len(right) > nimLength {
		right = right[:nimLength]
	}
	if len(right) < len(left) {
		right = left[:len(left)-len(right)] + right
	}

	lowerStr := left + strings.Repeat("0", nimLength-len(left))
	upperStr := right + strings.Repeat("0", nimLength-len(right))
	lower, err1 := strconv.ParseInt(lowerStr, 10, 32)
	upper, err2 := strconv.ParseInt(upperStr, 10, 32)
	if err1 != nil || err2 != nil || lower <= 0 || upper <= 0 {
		return 0, 0, false
	}
	if upper < lower {
		lower, upper = upper, lower
	}
	return int32(lower), int32(upper), true
}

func isPositiveDigits(s string) bool {
	if s == "" {
		return false
	}
	allZero := true
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
		if s[i] != '0' {
			allZero = false
		}
	}
	return !allZero
}
