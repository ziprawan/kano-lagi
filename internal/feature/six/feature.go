package six

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"go.mau.fi/whatsmeow/types"

	"kano/internal/bot"
	"kano/internal/store"
	"kano/internal/wa"
)

// Feature owns the .six and .resolve-subject commands plus background scheduler.
type Feature struct {
	svc       *Service
	scheduler *Scheduler
	db        *store.DB
}

func New(db *store.DB, waClient *wa.Client, ownerJID types.JID, log *slog.Logger) *Feature {
	svc := NewService(db, log)
	return &Feature{
		svc:       svc,
		scheduler: NewScheduler(svc, db, waClient, ownerJID),
		db:        db,
	}
}

func (f *Feature) Service() *Service     { return f.svc }
func (f *Feature) Scheduler() *Scheduler { return f.scheduler }

// Register attaches .six and hidden owner-only .resolve-subject to r.
func (f *Feature) Register(r *bot.Router) {
	r.RegisterCommand(bot.Command{
		Name:        "six",
		Category:    "Akademik",
		Summary:     "Ikuti perubahan kelas & atur pengingat jadwal SIX ITB",
		Usage:       "{prefix}six <help | follow | unfollow | list | reminder | unreminder | update>",
		Description: "Utilitas jadwal SIX ITB (digunakan di chat pribadi / DM):\n• `{prefix}six follow <KODE-KELAS>` (`f`): ikuti perubahan kelas (mis. `ET1201-01`)\n• `{prefix}six unfollow <KODE-KELAS>` (`uf`): berhenti mengikuti kelas\n• `{prefix}six list` (`l`): lihat daftar kelas yang diikuti\n• `{prefix}six reminder` (`r`): lihat daftar pengingat beserta ID\n• `{prefix}six reminder <KODE-KELAS> [offset]`: tambah pengingat (mis. `-15m`, `^-10m`, `0`, `^`)\n• `{prefix}six unreminder <id>` (`ur`): hapus pengingat berdasarkan ID\n• `{prefix}six help [subperintah]`: panduan detail",
		Scope:       bot.ScopeAny,
		Access:      bot.AccessAll,
		Run:         f.handleSix,
	})

	r.RegisterCommand(bot.Command{
		Name:        "resolve-subject",
		Aliases:     []string{"rs"},
		Category:    "Admin",
		Summary:     "Petakan kode mata kuliah SIX ke ID subject di database",
		Usage:       "{prefix}resolve-subject <KODE>=<ID> ...",
		Description: "Menyimpan atau memperbarui pemetaan kode mata kuliah 6 karakter ke ID subject SIX di tabel `six_subject_map`.\nContoh: `{prefix}resolve-subject IF2110=40123 ET1201=40456`",
		Scope:       bot.ScopeAny,
		Access:      bot.AccessOwner,
		Hidden:      true,
		Run:         f.handleResolveSubject,
	})
}

func (f *Feature) handleSix(ctx context.Context, c *bot.Context) error {
	if len(c.Cmd.Args) == 0 {
		return f.cmdHelp(ctx, c, "")
	}

	sub := strings.ToLower(c.Cmd.Args[0])
	switch sub {
	case "help", "h":
		topic := ""
		if len(c.Cmd.Args) >= 2 {
			topic = strings.ToLower(c.Cmd.Args[1])
		}
		return f.cmdHelp(ctx, c, topic)
	case "follow", "f":
		return f.cmdFollow(ctx, c)
	case "unfollow", "uf":
		return f.cmdUnfollow(ctx, c)
	case "list", "l":
		return f.cmdListFollowers(ctx, c)
	case "reminder", "r":
		return f.cmdReminder(ctx, c)
	case "unreminder", "ur":
		return f.cmdUnreminder(ctx, c)
	case "update", "u":
		return f.cmdUpdate(ctx, c)
	default:
		_, err := c.QuoteReplyf(ctx, "Subperintah `%s` tidak dikenal. Ketik `%ssix help` untuk melihat panduan.", sub, c.Cmd.Prefix)
		return err
	}
}

func (f *Feature) cmdHelp(ctx context.Context, c *bot.Context, topic string) error {
	p := c.Cmd.Prefix
	switch topic {
	case "follow", "f", "unfollow", "uf", "list", "l":
		_, err := c.QuoteReplyf(ctx,
			"*Bantuan SIX — Follow Kelas*\n\n• `%ssix follow <KODE-KELAS>` (`f`) — terima notifikasi bila jadwal, ruang, dosen, atau kuota kelas berubah.\n• `%ssix unfollow <KODE-KELAS>` (`uf`) — berhenti menerima notifikasi kelas.\n• `%ssix list` (`l`) — tampilkan kelas yang sedang diikuti.\n\nContoh: `%ssix f IF2110-01` (hanya di chat pribadi).",
			p, p, p, p,
		)
		return err
	case "reminder", "r", "unreminder", "ur":
		_, err := c.QuoteReplyf(ctx,
			"*Bantuan SIX — Pengingat Jadwal*\n\n• `%ssix reminder` (`r`) — lihat daftar pengingat aktif beserta ID.\n• `%ssix reminder <KODE-KELAS> [offset]` — tambah pengingat kelas.\n• `%ssix unreminder <id>` (`ur`) — hapus pengingat berdasarkan ID.\n\n*Format offset* (maks. ±1 pekan):\n• Kosong / `0`: tepat saat kelas dimulai\n• `-15m` atau `-15`: 15 menit sebelum mulai\n• `+10m`: 10 menit setelah mulai\n• `^`: tepat saat kelas berakhir\n• `^-10m`: 10 menit sebelum berakhir\n• `1d2h30m`: kombinasi hari (`d`), jam (`h`), menit (`m`)\n\nContoh: `%ssix r IF2110-01 -15m`",
			p, p, p, p,
		)
		return err
	default:
		_, err := c.QuoteReplyf(ctx,
			"*Utilitas SIX ITB*\n\nPerintah yang tersedia (khusus chat pribadi / DM):\n• `%ssix follow <KODE-KELAS>` (`f`) — ikuti perubahan kelas\n• `%ssix unfollow <KODE-KELAS>` (`uf`) — berhenti mengikuti kelas\n• `%ssix list` (`l`) — daftar kelas yang diikuti\n• `%ssix reminder [KODE-KELAS] [offset]` (`r`) — lihat/tambah pengingat jadwal\n• `%ssix unreminder <id>` (`ur`) — hapus pengingat\n• `%ssix help <follow|reminder>` — panduan detail\n\nSinkronisasi jadwal berjalan otomatis setiap jam bila cookie SIX aktif.",
			p, p, p, p, p, p,
		)
		return err
	}
}

func (f *Feature) cmdFollow(ctx context.Context, c *bot.Context) error {
	if c.IsGroup() {
		_, err := c.QuoteReply(ctx, "Perintah ini hanya dapat digunakan di chat pribadi (DM).")
		return err
	}
	if len(c.Cmd.Args) != 2 {
		_, err := c.QuoteReplyf(ctx, "Penggunaan: `%ssix follow <KODE-KELAS>` (contoh: `IF2110-01`).", c.Cmd.Prefix)
		return err
	}
	code, num, err := parseClassCode(c.Cmd.Args[1])
	if err != nil {
		_, err = c.QuoteReplyf(ctx, "Format kelas salah: %s. Contoh yang benar: `IF2110-01`.", err.Error())
		return err
	}

	cls, err := f.db.Queries.FindLatestSixClassByCodeAndNumber(ctx, store.FindLatestSixClassByCodeAndNumberParams{
		Upper:       code,
		ClassNumber: num,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		_, err = c.QuoteReplyf(ctx, "Kelas *%s-%02d* tidak ditemukan di database SIX aktif.", code, num)
		return err
	}
	if err != nil {
		return err
	}

	rows, err := f.db.Queries.InsertSixFollower(ctx, store.InsertSixFollowerParams{
		Jid:            c.ChatJID(ctx).String(),
		SubjectClassID: cls.ID,
	})
	if err != nil {
		return err
	}
	if rows == 0 {
		_, err = c.QuoteReplyf(ctx, "Anda sudah mengikuti kelas *%s-%02d* (%s).", cls.SubjectCode, cls.ClassNumber, cls.SubjectName)
		return err
	}
	_, err = c.QuoteReplyf(ctx, "Berhasil mengikuti kelas *%s-%02d* (%s).", cls.SubjectCode, cls.ClassNumber, cls.SubjectName)
	return err
}

func (f *Feature) cmdUnfollow(ctx context.Context, c *bot.Context) error {
	if c.IsGroup() {
		_, err := c.QuoteReply(ctx, "Perintah ini hanya dapat digunakan di chat pribadi (DM).")
		return err
	}
	if len(c.Cmd.Args) != 2 {
		_, err := c.QuoteReplyf(ctx, "Penggunaan: `%ssix unfollow <KODE-KELAS>` (contoh: `IF2110-01`).", c.Cmd.Prefix)
		return err
	}
	code, num, err := parseClassCode(c.Cmd.Args[1])
	if err != nil {
		_, err = c.QuoteReplyf(ctx, "Format kelas salah: %s.", err.Error())
		return err
	}

	cls, err := f.db.Queries.FindLatestSixClassByCodeAndNumber(ctx, store.FindLatestSixClassByCodeAndNumberParams{
		Upper:       code,
		ClassNumber: num,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		_, err = c.QuoteReplyf(ctx, "Kelas *%s-%02d* tidak ditemukan.", code, num)
		return err
	}
	if err != nil {
		return err
	}

	rows, err := f.db.Queries.DeleteSixFollower(ctx, store.DeleteSixFollowerParams{
		Jid:            c.ChatJID(ctx).String(),
		SubjectClassID: cls.ID,
	})
	if err != nil {
		return err
	}
	if rows == 0 {
		_, err = c.QuoteReplyf(ctx, "Anda belum mengikuti kelas *%s-%02d*.", cls.SubjectCode, cls.ClassNumber)
		return err
	}
	_, err = c.QuoteReplyf(ctx, "Berhasil berhenti mengikuti kelas *%s-%02d* (%s).", cls.SubjectCode, cls.ClassNumber, cls.SubjectName)
	return err
}

func (f *Feature) cmdListFollowers(ctx context.Context, c *bot.Context) error {
	if c.IsGroup() {
		_, err := c.QuoteReply(ctx, "Perintah ini hanya dapat digunakan di chat pribadi (DM).")
		return err
	}
	rows, err := f.db.Queries.ListSixFollowersByJID(ctx, c.ChatJID(ctx).String())
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		_, err = c.QuoteReplyf(ctx, "Anda belum mengikuti kelas SIX mana pun. Gunakan `%ssix follow <KODE-KELAS>`.", c.Cmd.Prefix)
		return err
	}
	var b strings.Builder
	b.WriteString("*Daftar Kelas SIX yang Diikuti:*\n\n")
	for i, r := range rows {
		status := ""
		if !r.IsActive {
			status = " *(nonaktif)*"
		}
		fmt.Fprintf(&b, "%d. *%s-%02d* — %s%s\n", i+1, r.SubjectCode, r.ClassNumber, r.SubjectName, status)
	}
	_, err = c.QuoteReply(ctx, strings.TrimSpace(b.String()))
	return err
}

func (f *Feature) cmdReminder(ctx context.Context, c *bot.Context) error {
	if c.IsGroup() {
		_, err := c.QuoteReply(ctx, "Perintah ini hanya dapat digunakan di chat pribadi (DM).")
		return err
	}

	jidStr := c.ChatJID(ctx).String()
	if len(c.Cmd.Args) == 1 {
		rows, err := f.db.Queries.ListSixRemindersByJID(ctx, jidStr)
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			_, err = c.QuoteReplyf(ctx, "Belum ada pengingat yang diatur. Lihat `%ssix help reminder`.", c.Cmd.Prefix)
			return err
		}

		var b strings.Builder
		b.WriteString("*Daftar Pengingat SIX:*\n\n")
		curClass := int32(-1)
		for _, r := range rows {
			if r.SubjectClassID != curClass {
				if curClass != -1 {
					b.WriteString("\n")
				}
				curClass = r.SubjectClassID
				fmt.Fprintf(&b, "*%s-%02d* (%s):\n", r.SubjectCode, r.ClassNumber, r.SubjectName)
			}
			fmt.Fprintf(&b, "• [#%d] %s\n", r.ID, describeOffset(int(r.OffsetMinutes), r.AnchorAtEnd))
		}
		fmt.Fprintf(&b, "\nHapus pengingat dengan `%ssix unreminder <id>`.", c.Cmd.Prefix)
		_, err = c.QuoteReply(ctx, b.String())
		return err
	}

	if len(c.Cmd.Args) > 3 {
		_, err := c.QuoteReplyf(ctx, "Terlalu banyak argumen. Penggunaan: `%ssix reminder <KODE-KELAS> [offset]`.", c.Cmd.Prefix)
		return err
	}

	code, num, err := parseClassCode(c.Cmd.Args[1])
	if err != nil {
		_, err = c.QuoteReplyf(ctx, "Format kelas salah: %s. Contoh yang benar: `IF2110-01`.", err.Error())
		return err
	}

	offsetMin := 0
	anchorAtEnd := false
	if len(c.Cmd.Args) == 3 {
		offsetMin, anchorAtEnd, err = ParseOffset(c.Cmd.Args[2])
		if err != nil {
			_, err = c.QuoteReplyf(ctx, "Format offset salah: %s. Contoh: `-15m`, `^-10m`, `+1h`, `^`, `0`.", err.Error())
			return err
		}
	}

	cls, err := f.db.Queries.FindLatestSixClassByCodeAndNumber(ctx, store.FindLatestSixClassByCodeAndNumberParams{
		Upper:       code,
		ClassNumber: num,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		_, err = c.QuoteReplyf(ctx, "Kelas *%s-%02d* tidak ditemukan di database SIX aktif.", code, num)
		return err
	}
	if err != nil {
		return err
	}

	rows, err := f.db.Queries.InsertSixReminder(ctx, store.InsertSixReminderParams{
		Jid:            jidStr,
		SubjectClassID: cls.ID,
		AnchorAtEnd:    anchorAtEnd,
		OffsetMinutes:  int32(offsetMin),
	})
	if err != nil {
		return err
	}

	desc := fmt.Sprintf("%s untuk %s-%02d (%s)", describeOffset(offsetMin, anchorAtEnd), cls.SubjectCode, cls.ClassNumber, cls.SubjectName)
	if rows == 0 {
		_, err = c.QuoteReplyf(ctx, "Pengingat *%s* sudah ada sebelumnya.", desc)
		return err
	}
	_, err = c.QuoteReplyf(ctx, "Berhasil menambahkan pengingat *%s*.", desc)
	return err
}

func (f *Feature) cmdUnreminder(ctx context.Context, c *bot.Context) error {
	if c.IsGroup() {
		_, err := c.QuoteReply(ctx, "Perintah ini hanya dapat digunakan di chat pribadi (DM).")
		return err
	}
	if len(c.Cmd.Args) != 2 {
		_, err := c.QuoteReplyf(ctx, "Penggunaan: `%ssix unreminder <id>` (lihat ID lewat `%ssix reminder`).", c.Cmd.Prefix, c.Cmd.Prefix)
		return err
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(c.Cmd.Args[1], "#"), 10, 64)
	if err != nil || id <= 0 {
		_, err = c.QuoteReply(ctx, "ID pengingat harus berupa angka positif.")
		return err
	}

	rows, err := f.db.Queries.DeleteSixReminder(ctx, store.DeleteSixReminderParams{
		ID:  id,
		Jid: c.ChatJID(ctx).String(),
	})
	if err != nil {
		return err
	}
	if rows == 0 {
		_, err = c.QuoteReplyf(ctx, "Pengingat #%d tidak ditemukan.", id)
		return err
	}
	_, err = c.QuoteReplyf(ctx, "Pengingat #%d berhasil dihapus.", id)
	return err
}

func (f *Feature) cmdUpdate(ctx context.Context, c *bot.Context) error {
	if !c.IsOwner(ctx) {
		_, err := c.QuoteReply(ctx, "Perintah ini hanya dapat digunakan oleh pemilik bot.")
		return err
	}
	if c.IsGroup() {
		_, err := c.QuoteReplyf(ctx, "Demi keamanan cookie SIX, jalankan `%ssix update` hanya melalui chat pribadi (DM).", c.Cmd.Prefix)
		return err
	}

	// Parse cookie and optional --force from RawArgs so '=' inside cookies stays intact.
	rest := stripFirstToken(c.Cmd.RawArgs)
	force := false
	var cookieTokens []string
	for _, tok := range strings.Fields(rest) {
		if tok == "--force" || tok == "-f" {
			force = true
			continue
		}
		cookieTokens = append(cookieTokens, tok)
	}
	if len(cookieTokens) > 0 {
		if err := f.svc.Fetcher().SetCookie(ctx, strings.Join(cookieTokens, " ")); err != nil {
			_, _ = c.QuoteReplyf(ctx, "Gagal menyimpan cookie SIX: %s.", err.Error())
			return err
		}
	}

	_, _ = c.QuoteReply(ctx, "Memulai sinkronisasi jadwal SIX... Mohon tunggu.")
	report, err := f.svc.Sync(ctx, force)
	if err != nil {
		switch {
		case errors.Is(err, ErrSyncInProgress):
			_, _ = c.QuoteReply(ctx, "Sinkronisasi SIX sedang berjalan. Tunggu hingga selesai.")
			return nil
		case errors.Is(err, ErrNoCookie):
			_, _ = c.QuoteReplyf(ctx, "Cookie SIX belum diatur. Kirim `%ssix update <cookie_khongguan>`.", c.Cmd.Prefix)
			return nil
		case errors.Is(err, ErrInvalidCredential):
			_, _ = c.QuoteReply(ctx, "Cookie SIX tidak valid atau sudah kedaluwarsa. Perbarui cookie lalu coba lagi.")
			return nil
		case errors.Is(err, ErrSubjectMapEmpty):
			_, _ = c.QuoteReplyf(ctx, "Tabel `six_subject_map` masih kosong. Isi data pemetaan kode matkul terlebih dahulu (atau gunakan `%sresolve-subject KODE=ID`).", c.Cmd.Prefix)
			return nil
		case errors.Is(err, ErrUnresolvedSubjects):
			_, _ = c.QuoteReplyf(ctx, "%s.\nTambahkan pemetaan dengan `%sresolve-subject KODE=ID`.", err.Error(), c.Cmd.Prefix)
			return nil
		case errors.Is(err, ErrMassRemoval):
			_, _ = c.QuoteReplyf(ctx, "⚠️ %s", err.Error())
			return nil
		default:
			_, _ = c.QuoteReplyf(ctx, "Sinkronisasi SIX gagal: %s", err.Error())
			return err
		}
	}

	f.scheduler.alertedFailure.Store(false)
	f.scheduler.notifyFollowers(ctx, report)

	_, err = c.QuoteReplyf(ctx,
		"Sinkronisasi SIX selesai (%d semester).\n• Kelas baru: *%d*\n• Kelas diperbarui: *%d*\n• Kelas dinonaktifkan: *%d*",
		len(report.Semesters), report.AddedClasses, report.ModifiedClasses, report.RemovedClasses,
	)
	return err
}

func (f *Feature) handleResolveSubject(ctx context.Context, c *bot.Context) error {
	if len(c.Cmd.Named) == 0 {
		_, err := c.QuoteReplyf(ctx, "Penggunaan: `%sresolve-subject <KODE>=<ID> ...` (contoh: `IF2110=40123`).", c.Cmd.Prefix)
		return err
	}

	type mapping struct {
		code string
		id   int32
	}
	entries := make([]mapping, 0, len(c.Cmd.Named))
	seenIDs := make(map[int32]string)

	for rawCode, vals := range c.Cmd.Named {
		code := strings.ToUpper(strings.TrimSpace(rawCode))
		if !isValidSubjectCode(code) {
			_, err := c.QuoteReplyf(ctx, "Kode mata kuliah `%s` tidak valid (harus 2 huruf diikuti 4 angka, mis. `IF2110`).", rawCode)
			return err
		}
		if len(vals) == 0 {
			_, err := c.QuoteReplyf(ctx, "ID untuk mata kuliah `%s` kosong.", code)
			return err
		}
		id, err := parseInt32(vals[len(vals)-1])
		if err != nil || id <= 0 {
			_, err = c.QuoteReplyf(ctx, "ID untuk `%s` harus bilangan bulat positif.", code)
			return err
		}
		if prevCode, dup := seenIDs[id]; dup && prevCode != code {
			_, err := c.QuoteReplyf(ctx, "ID `%d` dipakai oleh dua kode sekaligus (`%s` dan `%s`).", id, prevCode, code)
			return err
		}
		seenIDs[id] = code
		entries = append(entries, mapping{code: code, id: id})
	}

	err := f.db.WithTx(ctx, func(q *store.Queries) error {
		for _, e := range entries {
			if err := q.DeleteSixSubjectMapBySubjectID(ctx, e.id); err != nil {
				return err
			}
			if err := q.UpsertSixSubjectMap(ctx, store.UpsertSixSubjectMapParams{
				Code:      e.code,
				SubjectID: e.id,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	_, err = c.QuoteReplyf(ctx, "Berhasil menyimpan %d pemetaan mata kuliah ke `six_subject_map`.", len(entries))
	return err
}

func parseClassCode(raw string) (code string, num int32, err error) {
	left, right, ok := strings.Cut(strings.TrimSpace(raw), "-")
	if !ok {
		return "", 0, errors.New("tanda hubung `-` tidak ditemukan")
	}
	code = strings.ToUpper(strings.TrimSpace(left))
	if !isValidSubjectCode(code) {
		return "", 0, fmt.Errorf("kode mata kuliah %q tidak valid", left)
	}
	n, perr := parseInt32(right)
	if perr != nil || n <= 0 {
		return "", 0, fmt.Errorf("nomor kelas %q harus angka positif", right)
	}
	return code, n, nil
}

func isValidSubjectCode(code string) bool {
	if len(code) != 6 {
		return false
	}
	for i := range 2 {
		if code[i] < 'A' || code[i] > 'Z' {
			return false
		}
	}
	for i := 2; i < 6; i++ {
		if code[i] < '0' || code[i] > '9' {
			return false
		}
	}
	return true
}

func describeOffset(offsetMin int, anchorAtEnd bool) string {
	anchor := "kelas dimulai"
	if anchorAtEnd {
		anchor = "kelas berakhir"
	}
	if offsetMin == 0 {
		return "tepat saat " + anchor
	}
	rel := "setelah"
	absMin := offsetMin
	if offsetMin < 0 {
		rel = "sebelum"
		absMin = -offsetMin
	}
	days := absMin / 1440
	hours := (absMin % 1440) / 60
	mins := absMin % 60
	var parts []string
	if days > 0 {
		parts = append(parts, fmt.Sprintf("%d hari", days))
	}
	if hours > 0 {
		parts = append(parts, fmt.Sprintf("%d jam", hours))
	}
	if mins > 0 {
		parts = append(parts, fmt.Sprintf("%d menit", mins))
	}
	return fmt.Sprintf("%s %s %s", strings.Join(parts, " "), rel, anchor)
}

func stripFirstToken(s string) string {
	s = strings.TrimSpace(s)
	idx := strings.IndexAny(s, " \t\r\n")
	if idx < 0 {
		return ""
	}
	return strings.TrimSpace(s[idx:])
}
