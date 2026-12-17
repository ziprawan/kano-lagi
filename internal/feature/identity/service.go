// Package identity keeps WhatsApp contacts, communities, groups, and group
// participants synchronized with PostgreSQL using a bounded TTL cache,
// singleflight RPC deduplication, and deadlock-free sorted batch upserts.
package identity

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"golang.org/x/sync/singleflight"

	"kano/internal/bot"
	"kano/internal/store"
	"kano/internal/wa"
)

const (
	maxCachedGroups         = 512
	groupCacheTTL           = 15 * time.Minute
	participantSyncCooldown = 30 * time.Second
	bulkUpsertChunkSize     = 500
)

type cachedGroup struct {
	group     store.Group
	expiresAt time.Time
}

// Service implements bot.IdentityProvider and real-time WhatsApp sync hooks.
type Service struct {
	db  *store.DB
	wa  *wa.Client
	log *slog.Logger

	sf singleflight.Group

	cacheMu sync.RWMutex
	groups  map[string]cachedGroup

	// Cooldown map prevents mentioning a non-member from spamming GetGroupInfo.
	syncMu       sync.Mutex
	lastPartSync map[string]time.Time
	rgMu         sync.Mutex
}

// New creates an identity synchronization service.
func New(db *store.DB, waClient *wa.Client, log *slog.Logger) *Service {
	return &Service{
		db:           db,
		wa:           waClient,
		log:          log.With("component", "identity"),
		groups:       make(map[string]cachedGroup),
		lastPartSync: make(map[string]time.Time),
	}
}

// EnsureContact canonicalizes jid (PN -> LID when known) and upserts the
// contact row without issuing a disk write when pushName has not changed.
func (s *Service) EnsureContact(ctx context.Context, jid types.JID, pushName string) (store.Contact, error) {
	canon := s.wa.CanonicalUserJID(ctx, jid)
	if canon.IsEmpty() || canon.User == "" {
		return store.Contact{}, errors.New("JID kontak kosong")
	}
	row, err := s.db.Queries.UpsertContact(ctx, store.UpsertContactParams{
		Jid:      canon.String(),
		PushName: pushName,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		// Under Postgres READ COMMITTED, two concurrent first-inserts of the same
		// JID can leave the CTE empty on the loser; re-read the committed row.
		return s.db.Queries.GetContactByJID(ctx, canon.String())
	}
	if err != nil {
		return store.Contact{}, err
	}
	return store.Contact(row), nil
}

// EnsureGroup returns the group row from the bounded TTL cache, PostgreSQL, or
// a deduplicated singleflight GetGroupInfo RPC if the group has not been seen yet.
func (s *Service) EnsureGroup(ctx context.Context, groupJID types.JID) (store.Group, error) {
	norm := groupJID.ToNonAD()
	if norm.Server != types.GroupServer || norm.User == "" {
		return store.Group{}, fmt.Errorf("JID grup tidak valid: %s", groupJID.String())
	}
	key := norm.String()

	if grp, ok := s.getCachedGroup(key); ok {
		return grp, nil
	}

	val, err, _ := s.sf.Do("group:"+key, func() (any, error) {
		if grp, ok := s.getCachedGroup(key); ok {
			return grp, nil
		}
		grp, err := s.db.Queries.GetGroupByJID(ctx, key)
		if err == nil {
			s.putCachedGroup(grp)
			return grp, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return store.Group{}, err
		}

		info, err := s.wa.GetGroupInfo(ctx, norm)
		if err != nil {
			return store.Group{}, err
		}
		synced, err := s.SyncGroupInfo(ctx, info)
		if err != nil {
			return store.Group{}, err
		}
		if synced == nil {
			return store.Group{}, fmt.Errorf("JID %s adalah komunitas induk, bukan grup", key)
		}
		return *synced, nil
	})
	if err != nil {
		return store.Group{}, err
	}
	return val.(store.Group), nil
}

// SyncGroupInfo persists a WhatsApp GroupInfo snapshot (and its participants)
// inside a single transaction. Returns (nil, nil) when info is a parent community.
func (s *Service) SyncGroupInfo(ctx context.Context, info *types.GroupInfo) (*store.Group, error) {
	if info == nil || info.JID.IsEmpty() {
		return nil, errors.New("GroupInfo kosong")
	}

	if info.IsParent {
		if _, err := s.db.Queries.UpsertCommunity(ctx, store.UpsertCommunityParams{
			Jid:  info.JID.ToNonAD().String(),
			Name: info.Name,
		}); err != nil {
			return nil, fmt.Errorf("upsert komunitas: %w", err)
		}
		return nil, nil
	}

	// Resolve optional parent community outside the DB transaction so network
	// latency never holds Postgres locks. On transient lookup failure, preserve
	// any existing community_id instead of silently unlinking the group.
	var (
		communityID       *int64
		preserveCommunity bool
	)
	if info.LinkedParentJID.Server == types.GroupServer && info.LinkedParentJID.User != "" {
		cid, err := s.ensureCommunity(ctx, info.LinkedParentJID.ToNonAD())
		if err != nil {
			s.log.Warn("gagal sinkronisasi komunitas induk, mempertahankan tautan lama",
				"group", info.JID.String(), "parent", info.LinkedParentJID.String(), "err", err)
			preserveCommunity = true
		} else {
			communityID = &cid
		}
	}

	// Resolve participant JIDs (preferring LID) and batch PN->LID lookups before TX.
	partRoles, partJIDs := s.resolveParticipants(ctx, info.Participants)

	var saved store.Group
	err := s.db.WithTx(ctx, func(q *store.Queries) error {
		grp, err := q.UpsertGroup(ctx, store.UpsertGroupParams{
			Jid:               info.JID.ToNonAD().String(),
			Name:              info.Name,
			CommunityID:       communityID,
			IsAnnouncement:    info.IsAnnounce,
			PreserveCommunity: preserveCommunity,
		})
		if err != nil {
			return fmt.Errorf("upsert grup: %w", err)
		}
		saved = grp

		if len(partJIDs) == 0 {
			return nil
		}

		// Sort JIDs before inserting contacts so concurrent syncs lock in the same order.
		sort.Strings(partJIDs)
		if err := q.InsertContactsIgnore(ctx, partJIDs); err != nil {
			return fmt.Errorf("insert kontak peserta: %w", err)
		}
		contacts, err := q.ListContactsByJIDs(ctx, partJIDs)
		if err != nil {
			return fmt.Errorf("muat ID kontak peserta: %w", err)
		}

		// Sort by contact_id ascending to prevent multi-row upsert deadlocks.
		sort.Slice(contacts, func(i, j int) bool { return contacts[i].ID < contacts[j].ID })
		contactIDs := make([]int64, 0, len(contacts))
		roles := make([]string, 0, len(contacts))
		for _, ct := range contacts {
			if role, ok := partRoles[ct.Jid]; ok {
				contactIDs = append(contactIDs, ct.ID)
				roles = append(roles, role)
			}
		}
		if len(contactIDs) == 0 {
			return nil
		}

		if err := q.MarkMissingParticipantsLeft(ctx, store.MarkMissingParticipantsLeftParams{
			GroupID:          grp.ID,
			ActiveContactIds: contactIDs,
		}); err != nil {
			return fmt.Errorf("tandai peserta keluar: %w", err)
		}
		if err := q.UpsertParticipants(ctx, store.UpsertParticipantsParams{
			GroupID:    grp.ID,
			ContactIds: contactIDs,
			Roles:      roles,
		}); err != nil {
			return fmt.Errorf("upsert peserta grup: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	s.putCachedGroup(saved)
	return &saved, nil
}

// ApplyGroupInfoEvent applies incremental WhatsApp group metadata and membership
// changes inside a single transaction and refreshes the cache.
func (s *Service) ApplyGroupInfoEvent(ctx context.Context, ev *events.GroupInfo) error {
	if ev == nil || ev.JID.IsEmpty() {
		return nil
	}
	grp, err := s.EnsureGroup(ctx, ev.JID)
	if err != nil {
		return err
	}

	// Batch-resolve all affected PN JIDs to LIDs before opening a DB transaction.
	allRaw := make([]types.JID, 0, len(ev.Join)+len(ev.Leave)+len(ev.Promote)+len(ev.Demote))
	allRaw = append(allRaw, ev.Join...)
	allRaw = append(allRaw, ev.Leave...)
	allRaw = append(allRaw, ev.Promote...)
	allRaw = append(allRaw, ev.Demote...)
	lidMap, _ := s.wa.ResolveManyToLID(ctx, allRaw)

	normalizeList := func(jids []types.JID) []string {
		seen := make(map[string]struct{}, len(jids))
		out := make([]string, 0, len(jids))
		for _, j := range jids {
			norm := j.ToNonAD()
			if norm.Server == types.DefaultUserServer {
				if lid, ok := lidMap[norm]; ok && !lid.IsEmpty() && lid.User != "" {
					norm = lid.ToNonAD()
				}
			}
			if norm.IsEmpty() || norm.User == "" {
				continue
			}
			str := norm.String()
			if _, ok := seen[str]; !ok {
				seen[str] = struct{}{}
				out = append(out, str)
			}
		}
		sort.Strings(out)
		return out
	}

	joins := normalizeList(ev.Join)
	leaves := normalizeList(ev.Leave)
	promotes := normalizeList(ev.Promote)
	demotes := normalizeList(ev.Demote)

	updated := grp
	err = s.db.WithTx(ctx, func(q *store.Queries) error {
		if ev.Name != nil || ev.Announce != nil {
			name := grp.Name
			announce := grp.IsAnnouncement
			if ev.Name != nil {
				name = ev.Name.Name
			}
			if ev.Announce != nil {
				announce = ev.Announce.IsAnnounce
			}
			u, err := q.UpdateGroupMeta(ctx, store.UpdateGroupMetaParams{
				ID:             grp.ID,
				Name:           name,
				IsAnnouncement: announce,
			})
			if err != nil {
				return err
			}
			updated = u
		}

		applyRole := func(jids []string, role string, upsert bool) error {
			if len(jids) == 0 {
				return nil
			}
			if upsert {
				if err := q.InsertContactsIgnore(ctx, jids); err != nil {
					return err
				}
			}
			cts, err := q.ListContactsByJIDs(ctx, jids)
			if err != nil || len(cts) == 0 {
				return err
			}
			sort.Slice(cts, func(i, j int) bool { return cts[i].ID < cts[j].ID })
			ids := make([]int64, len(cts))
			roles := make([]string, len(cts))
			for i, ct := range cts {
				ids[i] = ct.ID
				roles[i] = role
			}
			if upsert {
				return q.UpsertParticipants(ctx, store.UpsertParticipantsParams{
					GroupID:    grp.ID,
					ContactIds: ids,
					Roles:      roles,
				})
			}
			return q.UpdateParticipantsRole(ctx, store.UpdateParticipantsRoleParams{
				GroupID:    grp.ID,
				ContactIds: ids,
				Role:       role,
			})
		}

		if err := applyRole(joins, "member", true); err != nil {
			return err
		}
		if err := applyRole(promotes, "admin", true); err != nil {
			return err
		}
		if err := applyRole(demotes, "member", false); err != nil {
			return err
		}
		if err := applyRole(leaves, "left", false); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}

	s.putCachedGroup(updated)
	return nil
}

// EnsureParticipant looks up a participant by contactID, refreshing from
// WhatsApp at most once per cooldown window if the row is missing.
func (s *Service) EnsureParticipant(ctx context.Context, groupID int64, groupJID types.JID, contactID int64) (bot.Participant, error) {
	row, err := s.db.Queries.GetParticipantByContact(ctx, store.GetParticipantByContactParams{
		GroupID:   groupID,
		ContactID: contactID,
	})
	if err == nil {
		return participantFromContactRow(row), nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return bot.Participant{}, err
	}

	if s.tryRefreshGroupWithCooldown(ctx, groupJID) {
		row, err = s.db.Queries.GetParticipantByContact(ctx, store.GetParticipantByContactParams{
			GroupID:   groupID,
			ContactID: contactID,
		})
		if err == nil {
			return participantFromContactRow(row), nil
		}
	}
	return bot.Participant{}, err
}

// GetParticipantByJID resolves userJID canonically (PN -> LID) and looks up
// their participant record in the group, refreshing once on cooldown if absent.
func (s *Service) GetParticipantByJID(ctx context.Context, groupID int64, groupJID types.JID, userJID types.JID) (bot.Participant, error) {
	canon := s.wa.CanonicalUserJID(ctx, userJID)
	if canon.IsEmpty() || canon.User == "" {
		return bot.Participant{}, pgx.ErrNoRows
	}
	row, err := s.db.Queries.GetParticipantByJID(ctx, store.GetParticipantByJIDParams{
		GroupID: groupID,
		Jid:     canon.String(),
	})
	if err == nil {
		return participantFromJIDRow(row), nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return bot.Participant{}, err
	}

	if s.tryRefreshGroupWithCooldown(ctx, groupJID) {
		row, err = s.db.Queries.GetParticipantByJID(ctx, store.GetParticipantByJIDParams{
			GroupID: groupID,
			Jid:     canon.String(),
		})
		if err == nil {
			return participantFromJIDRow(row), nil
		}
	}
	return bot.Participant{}, err
}

// SetGroupGameAllowed atomically toggles is_game_allowed and updates the cache.
func (s *Service) SetGroupGameAllowed(ctx context.Context, groupID int64, allowed bool) (store.Group, error) {
	grp, err := s.db.Queries.SetGroupGameAllowed(ctx, store.SetGroupGameAllowedParams{
		ID:            groupID,
		IsGameAllowed: allowed,
	})
	if err == nil {
		s.putCachedGroup(grp)
	}
	return grp, err
}

// SetGroupConfessAllowed atomically toggles is_confess_allowed and updates the cache.
func (s *Service) SetGroupConfessAllowed(ctx context.Context, groupID int64, allowed bool) (store.Group, error) {
	grp, err := s.db.Queries.SetGroupConfessAllowed(ctx, store.SetGroupConfessAllowedParams{
		ID:               groupID,
		IsConfessAllowed: allowed,
	})
	if err == nil {
		s.putCachedGroup(grp)
	}
	return grp, err
}

// BulkUpsertPushNames upserts push names in sorted chunks to avoid deadlocks
// and PostgreSQL parameter-count limits during HistorySync.
func (s *Service) BulkUpsertPushNames(ctx context.Context, pushNames map[types.JID]string) error {
	if len(pushNames) == 0 {
		return nil
	}
	type pair struct {
		jid  string
		name string
	}
	pairs := make([]pair, 0, len(pushNames))
	for j, name := range pushNames {
		norm := j.ToNonAD()
		if norm.IsEmpty() || norm.User == "" || name == "" {
			continue
		}
		pairs = append(pairs, pair{jid: norm.String(), name: name})
	}
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].jid < pairs[j].jid })

	for start := 0; start < len(pairs); start += bulkUpsertChunkSize {
		end := min(start+bulkUpsertChunkSize, len(pairs))
		jids := make([]string, end-start)
		names := make([]string, end-start)
		for i, p := range pairs[start:end] {
			jids[i] = p.jid
			names[i] = p.name
		}
		if err := s.db.Queries.BulkUpsertContactPushNames(ctx, store.BulkUpsertContactPushNamesParams{
			Jids:      jids,
			PushNames: names,
		}); err != nil {
			return err
		}
	}
	return nil
}

// RefreshAllGroups re-fetches GroupInfo from WhatsApp for every known DB group.
func (s *Service) RefreshAllGroups(ctx context.Context) (refreshed, failed int, err error) {
	if !s.rgMu.TryLock() {
		return 0, 0, errors.New("proses penyegaran grup sedang berjalan")
	}
	defer s.rgMu.Unlock()

	groups, err := s.db.Queries.ListAllGroups(ctx)
	if err != nil {
		return 0, 0, err
	}

	for _, g := range groups {
		if ctx.Err() != nil {
			return refreshed, failed, ctx.Err()
		}
		jid, perr := types.ParseJID(g.Jid)
		if perr != nil {
			failed++
			continue
		}
		info, gerr := s.wa.GetGroupInfo(ctx, jid)
		if gerr != nil {
			s.log.Warn("gagal menyegarkan info grup", "group", g.Jid, "err", gerr)
			failed++
			continue
		}
		if _, serr := s.SyncGroupInfo(ctx, info); serr != nil {
			s.log.Warn("gagal menyimpan hasil sinkronisasi grup", "group", g.Jid, "err", serr)
			failed++
			continue
		}
		refreshed++
	}
	return refreshed, failed, nil
}

func (s *Service) ensureCommunity(ctx context.Context, parentJID types.JID) (int64, error) {
	comm, err := s.db.Queries.GetCommunityByJID(ctx, parentJID.String())
	if err == nil {
		return comm.ID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	info, err := s.wa.GetGroupInfo(ctx, parentJID)
	if err != nil {
		return 0, err
	}
	saved, err := s.db.Queries.UpsertCommunity(ctx, store.UpsertCommunityParams{
		Jid:  info.JID.ToNonAD().String(),
		Name: info.Name,
	})
	if err != nil {
		return 0, err
	}
	return saved.ID, nil
}

func (s *Service) resolveParticipants(ctx context.Context, raw []types.GroupParticipant) (map[string]string, []string) {
	var pnsToResolve []types.JID
	for _, p := range raw {
		if p.LID.IsEmpty() && p.JID.Server == types.DefaultUserServer {
			pnsToResolve = append(pnsToResolve, p.JID.ToNonAD())
		}
	}
	lidMap, _ := s.wa.ResolveManyToLID(ctx, pnsToResolve)

	roles := make(map[string]string, len(raw))
	jids := make([]string, 0, len(raw))
	for _, p := range raw {
		j := p.LID.ToNonAD()
		if j.IsEmpty() || j.User == "" {
			j = p.JID.ToNonAD()
			if j.Server == types.DefaultUserServer {
				if resolved, ok := lidMap[j]; ok && !resolved.IsEmpty() && resolved.User != "" {
					j = resolved.ToNonAD()
				}
			}
		}
		if j.IsEmpty() || j.User == "" {
			continue
		}
		str := j.String()
		if _, exists := roles[str]; !exists {
			jids = append(jids, str)
		}
		roles[str] = mapWhatsAppRole(p)
	}
	return roles, jids
}

func mapWhatsAppRole(p types.GroupParticipant) string {
	switch {
	case p.IsSuperAdmin:
		return "superadmin"
	case p.IsAdmin:
		return "admin"
	default:
		return "member"
	}
}

func (s *Service) tryRefreshGroupWithCooldown(ctx context.Context, groupJID types.JID) bool {
	key := groupJID.ToNonAD().String()
	now := time.Now()

	s.syncMu.Lock()
	if last, ok := s.lastPartSync[key]; ok && now.Sub(last) < participantSyncCooldown {
		s.syncMu.Unlock()
		return false
	}
	s.lastPartSync[key] = now
	s.syncMu.Unlock()

	info, err := s.wa.GetGroupInfo(ctx, groupJID.ToNonAD())
	if err != nil {
		s.log.Debug("gagal refresh grup saat mencari peserta", "group", key, "err", err)
		return false
	}
	if _, err := s.SyncGroupInfo(ctx, info); err != nil {
		s.log.Warn("gagal menyimpan refresh peserta grup", "group", key, "err", err)
		return false
	}
	return true
}

func (s *Service) getCachedGroup(jid string) (store.Group, bool) {
	s.cacheMu.RLock()
	entry, ok := s.groups[jid]
	s.cacheMu.RUnlock()
	if !ok || time.Now().After(entry.expiresAt) {
		return store.Group{}, false
	}
	return entry.group, true
}

func (s *Service) putCachedGroup(grp store.Group) {
	now := time.Now()
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()

	if len(s.groups) >= maxCachedGroups {
		// Evict expired entries first, then oldest entry if still full.
		var oldestKey string
		var oldestExp time.Time
		for k, v := range s.groups {
			if now.After(v.expiresAt) {
				delete(s.groups, k)
				continue
			}
			if oldestKey == "" || v.expiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = v.expiresAt
			}
		}
		if len(s.groups) >= maxCachedGroups && oldestKey != "" {
			delete(s.groups, oldestKey)
		}
	}
	s.groups[grp.Jid] = cachedGroup{
		group:     grp,
		expiresAt: now.Add(groupCacheTTL),
	}
}

func participantFromContactRow(r store.GetParticipantByContactRow) bot.Participant {
	return bot.Participant{
		ID:         r.ID,
		GroupID:    r.GroupID,
		ContactID:  r.ContactID,
		Role:       r.Role,
		ContactJID: r.ContactJid,
		PushName:   r.PushName,
		CustomName: r.CustomName,
	}
}

func participantFromJIDRow(r store.GetParticipantByJIDRow) bot.Participant {
	return bot.Participant{
		ID:         r.ID,
		GroupID:    r.GroupID,
		ContactID:  r.ContactID,
		Role:       r.Role,
		ContactJID: r.ContactJid,
		PushName:   r.PushName,
		CustomName: r.CustomName,
	}
}
