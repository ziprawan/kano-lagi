package six

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"go.mau.fi/whatsmeow/types"

	"kano/internal/platform"
	"kano/internal/store"
	"kano/internal/wa"
)

const reminderCatchupWindow = 10 * time.Minute

// Scheduler wires the hourly SIX schedule sync job and the 1-minute class
// reminder dispatcher into platform.Scheduler.
type Scheduler struct {
	svc      *Service
	db       *store.DB
	wa       *wa.Client
	ownerJID types.JID

	// Deduplicates owner failure alerts so a broken cookie does not spam every hour.
	alertedFailure atomic.Bool
}

func NewScheduler(svc *Service, db *store.DB, waClient *wa.Client, ownerJID types.JID) *Scheduler {
	return &Scheduler{
		svc:      svc,
		db:       db,
		wa:       waClient,
		ownerJID: ownerJID,
	}
}

// RegisterJobs adds both SIX background cron jobs to sched.
func (s *Scheduler) RegisterJobs(sched *platform.Scheduler, syncSpec string) error {
	if err := sched.AddJob("six_reminders", "* * * * *", 45*time.Second, s.runReminderTick); err != nil {
		return err
	}
	if strings.EqualFold(strings.TrimSpace(syncSpec), "off") {
		return nil
	}
	return sched.AddJob("six_sync", syncSpec, 10*time.Minute, s.runHourlySync)
}

func (s *Scheduler) runHourlySync(ctx context.Context) error {
	if !s.svc.Fetcher().HasCookie(ctx) {
		s.svc.log.Debug("melewati sinkronisasi SIX terjadwal: cookie belum diatur")
		return nil
	}

	report, err := s.svc.Sync(ctx, false)
	if err != nil {
		if errors.Is(err, ErrInvalidCredential) || errors.Is(err, ErrMassRemoval) || errors.Is(err, ErrSubjectMapEmpty) {
			s.notifyOwnerOnce(ctx, fmt.Sprintf("⚠️ *Sinkronisasi SIX Gagal*\n\n%s", err.Error()))
		}
		return err
	}

	s.alertedFailure.Store(false)
	s.notifyFollowers(ctx, report)
	return nil
}

func (s *Scheduler) notifyOwnerOnce(ctx context.Context, msg string) {
	if s.ownerJID.IsEmpty() || !s.alertedFailure.CompareAndSwap(false, true) {
		return
	}
	if _, err := s.wa.SendText(ctx, s.ownerJID, msg, nil); err != nil {
		s.svc.log.Warn("gagal mengirim peringatan SIX ke pemilik bot", "err", err)
	}
}

func (s *Scheduler) notifyFollowers(ctx context.Context, report SyncReport) {
	for _, sem := range report.Semesters {
		// Skip notifications on the very first scrape of a brand-new semester.
		if sem.ExistingActiveCount == 0 {
			continue
		}
		for _, mod := range sem.ModifiedClasses {
			msg := formatClassChangeMessage(mod)
			if msg == "" {
				continue
			}
			s.broadcastToFollowers(ctx, mod.Class.ID, msg)
		}
		for _, rem := range sem.RemovedClasses {
			msg := fmt.Sprintf(
				"📢 *Perubahan Kelas SIX*\n*%s-%02d* (%s)\n\nKelas ini tidak lagi muncul pada jadwal SIX (ditandai nonaktif).",
				rem.SubjectCode, rem.ClassNumber, rem.SubjectName,
			)
			s.broadcastToFollowers(ctx, rem.ID, msg)
		}
	}
}

func (s *Scheduler) broadcastToFollowers(ctx context.Context, classID int32, msg string) {
	jids, err := s.db.Queries.ListSixFollowersByClassID(ctx, classID)
	if err != nil {
		s.svc.log.Error("gagal memuat pengikut kelas SIX", "class_id", classID, "err", err)
		return
	}
	for _, rawJID := range jids {
		jid, perr := types.ParseJID(rawJID)
		if perr != nil {
			continue
		}
		if _, serr := s.wa.SendText(ctx, jid, msg, nil); serr != nil {
			s.svc.log.Warn("gagal mengirim notifikasi perubahan SIX", "jid", rawJID, "class_id", classID, "err", serr)
		}
	}
}

func (s *Scheduler) runReminderTick(ctx context.Context) error {
	now := time.Now()
	due, err := s.db.Queries.ListDueSixReminders(ctx, store.ListDueSixRemindersParams{
		WindowStart: now.Add(-reminderCatchupWindow),
		WindowEnd:   now,
	})
	if err != nil {
		return fmt.Errorf("kueri reminder SIX jatuh tempo: %w", err)
	}

	for _, item := range due {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		jid, err := types.ParseJID(item.Jid)
		if err != nil {
			s.svc.log.Warn("JID reminder SIX tidak valid", "jid", item.Jid, "reminder_id", item.ReminderID)
			continue
		}

		msg := formatReminderNotification(item)
		if _, err := s.wa.SendText(ctx, jid, msg, nil); err != nil {
			s.svc.log.Warn("gagal mengirim reminder SIX", "jid", item.Jid, "reminder_id", item.ReminderID, "err", err)
			continue
		}

		if err := s.db.Queries.RecordSixReminderDelivery(ctx, store.RecordSixReminderDeliveryParams{
			ReminderID:   item.ReminderID,
			ScheduleID:   item.ScheduleID,
			ScheduledFor: item.ScheduledFor,
		}); err != nil {
			s.svc.log.Error("gagal mencatat delivery reminder SIX", "reminder_id", item.ReminderID, "err", err)
		}
	}
	return nil
}

func formatReminderNotification(item store.ListDueSixRemindersRow) string {
	loc := platform.Jakarta()
	startWIB := item.StartsAt.In(loc)
	endWIB := item.EndsAt.In(loc)

	var b strings.Builder
	fmt.Fprintf(&b, "⏰ *Pengingat Kelas SIX*\n*%s-%02d* — %s\n\n", item.SubjectCode, item.ClassNumber, item.SubjectName)
	fmt.Fprintf(&b, "• Waktu pengingat: %s\n", describeOffset(int(item.OffsetMinutes), item.AnchorAtEnd))
	fmt.Fprintf(&b, "• Jadwal: %s, %s–%s WIB\n", startWIB.Format("02 Jan 2006"), startWIB.Format("15:04"), endWIB.Format("15:04"))
	fmt.Fprintf(&b, "• Aktivitas: %s (%s)\n", formatActivityID(item.Activity), formatMethodID(item.Method))
	if len(item.Rooms) > 0 {
		fmt.Fprintf(&b, "• Ruangan: %s\n", strings.Join(item.Rooms, ", "))
	}
	if item.EdunexClassID != nil && *item.EdunexClassID > 0 {
		fmt.Fprintf(&b, "• Edunex: https://edunex.itb.ac.id/courses/%d\n", *item.EdunexClassID)
	}
	if item.TeamsLink != "" {
		fmt.Fprintf(&b, "• Teams: %s\n", item.TeamsLink)
	}
	return strings.TrimSpace(b.String())
}

func formatClassChangeMessage(mod ClassChange) string {
	var lines []string
	if mod.Reactivated {
		lines = append(lines, "• Kelas diaktifkan kembali di SIX")
	}
	if mod.QuotaChanged {
		lines = append(lines, fmt.Sprintf("• Kuota: %s → %s", formatOptInt(mod.OldQuota), formatOptInt(mod.Class.Quota)))
	}
	if mod.LecturersChanged {
		lines = append(lines, fmt.Sprintf("• Dosen: %s", nonEmptyJoin(mod.Class.Lecturers, "-")))
	}
	if mod.EdunexChanged {
		lines = append(lines, fmt.Sprintf("• ID Edunex: %s", formatOptInt(mod.Class.EdunexClassID)))
	}
	if mod.TeamsChanged {
		link := mod.Class.TeamsLink
		if link == "" {
			link = "(dihapus)"
		}
		lines = append(lines, fmt.Sprintf("• Tautan Teams: %s", link))
	}
	if mod.ConstraintsDiff {
		lines = append(lines, "• Batasan peserta kelas diperbarui")
	}
	loc := platform.Jakarta()
	for _, sc := range mod.AddedSchedules {
		lines = append(lines, fmt.Sprintf("• Jadwal ditambah: %s %s–%s WIB (%s, ruang: %s)",
			sc.StartsAt.In(loc).Format("02 Jan"), sc.StartsAt.In(loc).Format("15:04"), sc.EndsAt.In(loc).Format("15:04"),
			formatActivityID(sc.Activity), nonEmptyJoin(sc.Rooms, "-")))
	}
	for _, rs := range mod.RemovedSchedules {
		lines = append(lines, fmt.Sprintf("• Jadwal dihapus: %s %s–%s WIB (%s)",
			rs.StartsAt.In(loc).Format("02 Jan"), rs.StartsAt.In(loc).Format("15:04"), rs.EndsAt.In(loc).Format("15:04"),
			formatActivityID(rs.Activity)))
	}
	for _, rc := range mod.RoomChanges {
		lines = append(lines, fmt.Sprintf("• Ruang berubah (%s %s WIB): %s → %s",
			rc.Schedule.StartsAt.In(loc).Format("02 Jan"), rc.Schedule.StartsAt.In(loc).Format("15:04"),
			nonEmptyJoin(rc.OldRooms, "-"), nonEmptyJoin(rc.NewRooms, "-")))
	}
	if len(lines) == 0 {
		return ""
	}
	return fmt.Sprintf("📢 *Perubahan Kelas SIX*\n*%s-%02d* (%s)\n\n%s",
		mod.Class.SubjectCode, mod.Class.ClassNumber, mod.Class.SubjectName, strings.Join(lines, "\n"))
}

func formatActivityID(code string) string {
	switch code {
	case "LECTURE":
		return "Kuliah"
	case "TUTORIAL":
		return "Tutorial"
	case "LAB_WORK":
		return "Praktikum"
	case "QUIZ":
		return "Kuis"
	case "MIDTERM":
		return "UTS"
	case "FINAL":
		return "UAS"
	default:
		return code
	}
}

func formatMethodID(code string) string {
	switch code {
	case "IN_PERSON":
		return "Tatap Muka"
	case "ONLINE":
		return "Online"
	case "HYBRID":
		return "Hybrid"
	default:
		return code
	}
}

func formatOptInt(v *int32) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("%d", *v)
}

func nonEmptyJoin(items []string, fallback string) string {
	if len(items) == 0 {
		return fallback
	}
	return strings.Join(items, ", ")
}
