package sawit

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	"kano/internal/bot"
	"kano/internal/platform"
	"kano/internal/store"
	"kano/internal/wa"
)

// WhatsApp rejects message edits after 15 minutes.
const waEditWindow = 15 * time.Minute

// Feature wires the .sawit command and challenge-acceptance reaction handler.
type Feature struct {
	svc *Service
}

func New(db *store.DB) *Feature {
	return &Feature{svc: NewService(db)}
}

// Register attaches .sawit and its reaction handler to r.
func (f *Feature) Register(r *bot.Router) {
	r.RegisterCommand(bot.Command{
		Name:         "sawit",
		Category:     "Game",
		Summary:      "Rawat, adu, transfer, dan cek peringkat sawit grup",
		Usage:        "{prefix}sawit [grow | stat | lb | bl | transfer <cm> <@user> | <taruhan_cm>]",
		Description:  "Minigame menumbuhkan pohon sawit di grup (reset harian pukul 00:00 WIB).\n• `{prefix}sawit` / `grow` (`g`): tumbuh 2–20 cm (90% tumbuh, 10% menyusut)\n• `{prefix}sawit stat` (`s`): lihat statistik sawitmu\n• `{prefix}sawit lb` (`l`): 10 sawit tertinggi\n• `{prefix}sawit bl`: 10 sawit terpendek\n• `{prefix}sawit transfer <cm> <@user>` (`tf`, `t`): transfer tinggi sawit\n• `{prefix}sawit <cm>`: tantang grup (50/50); siapa pun bisa bereaksi emoji untuk menerima",
		Scope:        bot.ScopeGroup,
		Access:       bot.AccessAll,
		RequireGames: true,
		Run:          f.handleCommand,
	})
	r.RegisterReaction(f.handleReaction)
}

func (f *Feature) handleCommand(ctx context.Context, c *bot.Context) error {
	if len(c.Cmd.Args) == 0 {
		return f.cmdGrow(ctx, c)
	}

	sub := strings.ToLower(c.Cmd.Args[0])
	switch sub {
	case "grow", "g":
		return f.cmdGrow(ctx, c)
	case "leaderboard", "lb", "l":
		return f.cmdLeaderboard(ctx, c, false)
	case "draobredael", "bl":
		return f.cmdLeaderboard(ctx, c, true)
	case "stat", "sta", "st", "s":
		return f.cmdStat(ctx, c)
	case "transfer", "tf", "t":
		return f.cmdTransfer(ctx, c)
	default:
		amount, err := parsePositiveInt32(sub)
		if err == nil {
			return f.cmdAttack(ctx, c, amount)
		}
		_, err = c.QuoteReplyf(ctx, "Subperintah `%s` tidak dikenal. Ketik `%shelp sawit` untuk melihat panduan.", sub, c.Cmd.Prefix)
		return err
	}
}

func (f *Feature) cmdGrow(ctx context.Context, c *bot.Context) error {
	grp, err := c.Group(ctx)
	if err != nil {
		return err
	}
	part, err := c.Participant(ctx)
	if err != nil {
		return err
	}

	now := time.Now()
	wait := platform.FormatUntilMidnight(now)
	res, err := f.svc.Grow(ctx, grp.ID, part.ID, now)
	if errors.Is(err, ErrAlreadyGrewToday) {
		_, err = c.QuoteReplyf(ctx, "Kamu sudah menanam sawit hari ini.\nTunggu *%s* lagi.", wait)
		return err
	}
	if err != nil {
		return err
	}

	if res.Forced {
		if res.Delta == 100 {
			_, err = c.QuoteReplyf(ctx,
				"Sawitmu dalam banget! Sementara dibantu naik *100 cm* dulu, sekarang tingginya *%d cm*.\nPeringkat di grup: *#%d*.\n\nTanam lagi dalam *%s*.",
				res.NewHeight, res.Rank, wait,
			)
			return err
		}
		_, err = c.QuoteReplyf(ctx,
			"Sawitmu minus ya? Sudah dikembalikan ke *0 cm*.\nPeringkat di grup: *#%d*.\n\nTanam lagi dalam *%s*.",
			res.Rank, wait,
		)
		return err
	}

	action := "tumbuh"
	absDelta := res.Delta
	if res.Delta < 0 {
		action = "menyusut"
		absDelta = -res.Delta
	}
	_, err = c.QuoteReplyf(ctx,
		"Sawitmu %s sebesar *%d cm* dan sekarang tingginya *%d cm*.\nPeringkat di grup: *#%d*.\n\nTanam lagi dalam *%s*.",
		action, absDelta, res.NewHeight, res.Rank, wait,
	)
	return err
}

func (f *Feature) cmdStat(ctx context.Context, c *bot.Context) error {
	grp, err := c.Group(ctx)
	if err != nil {
		return err
	}
	part, err := c.Participant(ctx)
	if err != nil {
		return err
	}
	prof, rank, err := f.svc.GetProfileAndRank(ctx, grp.ID, part.ID)
	if err != nil {
		return err
	}

	losses := prof.AttackTotal - prof.AttackWin
	_, err = c.QuoteReplyf(ctx,
		"*Statistik Sawit — %s*\n• Tinggi: *%d cm*\n• Peringkat: *#%d*\n• Duel: *%d* (Menang: %d, Kalah: %d, Winrate: %.2f%%)\n• Didapat dari duel: *+%d cm*\n• Hilang dari duel: *-%d cm*",
		prof.DisplayName, prof.Height, rank,
		prof.AttackTotal, prof.AttackWin, losses,
		winRatePercent(prof.AttackWin, prof.AttackTotal),
		prof.AttackAcquiredHeight, prof.AttackLostHeight,
	)
	return err
}

func (f *Feature) cmdLeaderboard(ctx context.Context, c *bot.Context, ascending bool) error {
	grp, err := c.Group(ctx)
	if err != nil {
		return err
	}
	rows, err := f.svc.Leaderboard(ctx, grp.ID, ascending)
	if err != nil {
		return err
	}
	if len(rows) == 0 {
		_, err = c.QuoteReply(ctx, "Belum ada pemain sawit di grup ini.")
		return err
	}

	title := "*Papan Peringkat Sawit Tertinggi*"
	if ascending {
		title = "*Papan Peringkat Sawit Terpendek*"
	}
	var b strings.Builder
	b.WriteString(title + "\n\n")
	for i, r := range rows {
		fmt.Fprintf(&b, "%d. %s — *%d cm*\n", i+1, r.DisplayName, r.Height)
	}
	_, err = c.QuoteReply(ctx, strings.TrimSpace(b.String()))
	return err
}

func (f *Feature) cmdTransfer(ctx context.Context, c *bot.Context) error {
	if len(c.Cmd.Args) < 3 {
		_, err := c.QuoteReplyf(ctx, "Penggunaan: `%ssawit transfer <jumlah_cm> <@target>`", c.Cmd.Prefix)
		return err
	}
	amount, err := parsePositiveInt32(c.Cmd.Args[1])
	if err != nil {
		_, err = c.QuoteReply(ctx, "Jumlah transfer harus berupa bilangan bulat positif (1 sampai 2.147.483.647).")
		return err
	}

	targetJID, ok := resolveMentionedTarget(c, c.Cmd.Args[2])
	if !ok {
		_, err = c.QuoteReply(ctx, "Mention pengguna tujuan dengan `@` untuk transfer sawit.")
		return err
	}

	grp, err := c.Group(ctx)
	if err != nil {
		return err
	}
	sender, err := c.Participant(ctx)
	if err != nil {
		return err
	}
	target, err := c.Identity.GetParticipantByJID(ctx, grp.ID, c.Info.Chat.ToNonAD(), targetJID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && target.Role == "left") {
		_, err = c.QuoteReply(ctx, "Pengguna tujuan tidak ditemukan sebagai anggota aktif grup ini.")
		return err
	}
	if err != nil {
		return err
	}

	res, err := f.svc.Transfer(ctx, sender.ID, target.ID, amount)
	if err != nil {
		switch {
		case errors.Is(err, ErrSelfTransfer):
			_, err = c.QuoteReply(ctx, "Tidak bisa mentransfer sawit ke diri sendiri.")
			return err
		case errors.Is(err, ErrInsufficientHeight):
			_, err = c.QuoteReply(ctx, "Tinggi sawitmu tidak mencukupi untuk jumlah transfer tersebut.")
			return err
		case errors.Is(err, ErrHeightOverflow):
			_, err = c.QuoteReply(ctx, "Tinggi sawit penerima sudah mencapai batas maksimum.")
			return err
		default:
			return err
		}
	}

	_, err = c.QuoteReplyf(ctx,
		"Berhasil mentransfer *%d cm* sawit ke *%s*.\n• Sawitmu sekarang: *%d cm*\n• Sawit %s sekarang: *%d cm*",
		amount, target.DisplayName(), res.SenderHeight, target.DisplayName(), res.ReceiverHeight,
	)
	return err
}

func (f *Feature) cmdAttack(ctx context.Context, c *bot.Context, amount int32) error {
	grp, err := c.Group(ctx)
	if err != nil {
		return err
	}
	part, err := c.Participant(ctx)
	if err != nil {
		return err
	}
	prof, _, err := f.svc.GetProfileAndRank(ctx, grp.ID, part.ID)
	if err != nil {
		return err
	}

	if prof.Height <= 0 {
		_, err = c.QuoteReplyf(ctx, "Kamu tidak bisa menantang saat tinggi sawitmu *%d cm*.", prof.Height)
		return err
	}
	if prof.Height < amount {
		_, err = c.QuoteReplyf(ctx, "Taruhan (%d cm) melebihi tinggi sawitmu saat ini (%d cm).", amount, prof.Height)
		return err
	}

	sent, err := c.QuoteReplyf(ctx,
		"*%s* menantang grup dengan taruhan *%d cm*!\nBerikan reaksi emoji apa saja pada pesan ini untuk menerima tantangan.",
		prof.DisplayName, amount,
	)
	if err != nil {
		return err
	}

	if err := f.svc.CreateAttack(ctx, grp.ID, part.ID, sent.ID, amount); err != nil {
		errMsg := "Gagal menyimpan tantangan sawit. Silakan coba lagi."
		_, _ = c.WA.EditMessage(ctx, c.Info.Chat, sent.ID, &waE2E.Message{Conversation: proto.String(errMsg)})
		return err
	}
	return nil
}

func (f *Feature) handleReaction(ctx context.Context, c *bot.Context, react *waE2E.ReactionMessage) (bool, error) {
	if !c.IsGroup() || react.GetText() == "" {
		return false, nil
	}
	key := react.GetKey()
	if !wa.IsReactedToMe(c.WA, key) {
		return false, nil
	}

	grp, err := c.Group(ctx)
	if err != nil || !grp.IsGameAllowed {
		return false, nil
	}
	acceptor, err := c.Participant(ctx)
	if err != nil {
		return false, err
	}

	out, err := f.svc.AcceptAttack(ctx, grp.ID, acceptor.ID, key.GetID())
	if errors.Is(err, ErrAttackNotFound) {
		return false, nil
	}
	if errors.Is(err, ErrAttackAlreadyClosed) || errors.Is(err, ErrSelfAccept) {
		return true, nil
	}
	if errors.Is(err, ErrAcceptorNoHeight) {
		msg := fmt.Sprintf("%s, tinggi sawitmu belum lebih dari 0 cm — tidak bisa menerima tantangan.", acceptor.DisplayName())
		if strings.Contains(err.Error(), ":-") {
			msg = fmt.Sprintf("%s, tinggi sawitmu masih minus — lunasi dulu utangnya sebelum duel!", acceptor.DisplayName())
		}
		_, _ = c.WA.SendText(ctx, c.Info.Chat, msg, challengeReplyContext(c.WA, key.GetID()))
		return true, nil
	}
	if errors.Is(err, ErrChallengerNoHeight) {
		_, _ = c.WA.SendText(ctx, c.Info.Chat, "Tantangan dibatalkan karena tinggi sawit penantang sudah tidak mencukupi.", challengeReplyContext(c.WA, key.GetID()))
		return true, nil
	}
	if err != nil {
		return true, err
	}

	winnerName, winnerHeight, winnerRank, winnerRate := out.ChallengerName, out.ChallengerHeight, out.ChallengerRank, out.ChallengerRate
	loserName, loserHeight, loserRank, loserRate := out.AcceptorName, out.AcceptorHeight, out.AcceptorRank, out.AcceptorRate
	if !out.ChallengerWon {
		winnerName, loserName = loserName, winnerName
		winnerHeight, loserHeight = loserHeight, winnerHeight
		winnerRank, loserRank = loserRank, winnerRank
		winnerRate, loserRate = loserRate, winnerRate
	}

	resultText := fmt.Sprintf(
		"Pemenangnya adalah *%s*! Sawitnya kini setinggi *%d cm*, sedangkan sawit *%s* menjadi *%d cm*.\n\n• Peringkat *%s*: *#%d* (winrate %.2f%%)\n• Peringkat *%s*: *#%d* (winrate %.2f%%)",
		winnerName, winnerHeight, loserName, loserHeight,
		winnerName, winnerRank, winnerRate,
		loserName, loserRank, loserRate,
	)

	// WhatsApp only permits editing messages within 15 minutes of creation.
	if time.Since(out.CreatedAt) <= waEditWindow {
		if _, err := c.WA.EditMessage(ctx, c.Info.Chat, key.GetID(), &waE2E.Message{Conversation: proto.String(resultText)}); err == nil {
			return true, nil
		}
	}
	_, err = c.WA.SendText(ctx, c.Info.Chat, resultText, challengeReplyContext(c.WA, key.GetID()))
	return true, err
}

func challengeReplyContext(cli *wa.Client, msgID string) *waE2E.ContextInfo {
	return &waE2E.ContextInfo{
		StanzaID:    proto.String(msgID),
		Participant: proto.String(cli.SelfCanonicalJID().String()),
		QuotedMessage: &waE2E.Message{
			Conversation: proto.String("Tantangan sawit"),
		},
	}
}

func resolveMentionedTarget(c *bot.Context, rawArg string) (types.JID, bool) {
	if ci := wa.ExtractContextInfo(c.Event.Message); ci != nil && len(ci.MentionedJID) > 0 {
		if parsed, err := types.ParseJID(ci.MentionedJID[0]); err == nil && !parsed.IsEmpty() {
			return parsed.ToNonAD(), true
		}
	}
	if strings.HasPrefix(rawArg, "@") && len(rawArg) > 1 {
		user := rawArg[1:]
		return types.NewJID(user, types.HiddenUserServer), true
	}
	return types.JID{}, false
}

func parsePositiveInt32(s string) (int32, error) {
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v <= 0 || v > math.MaxInt32 {
		return 0, ErrInvalidAmount
	}
	return int32(v), nil
}
