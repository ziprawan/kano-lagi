// Package sawit implements the per-group Sawit minigame (daily grow, attacks
// resolved via emoji reactions, transfers, leaderboards, and stats).
// All multi-row updates lock profiles in ascending participant_id order inside
// a single PostgreSQL transaction to prevent deadlocks and double-spends.
package sawit

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"

	"kano/internal/platform"
	"kano/internal/store"
)

const (
	growProbability  = 0.90
	leaderboardLimit = 10
)

var (
	ErrAlreadyGrewToday    = errors.New("sudah menanam sawit hari ini")
	ErrInvalidAmount       = errors.New("jumlah harus di antara 1 sampai 2147483647")
	ErrSelfTransfer        = errors.New("tidak bisa transfer ke diri sendiri")
	ErrInsufficientHeight  = errors.New("tinggi sawit tidak mencukupi")
	ErrHeightOverflow      = errors.New("tinggi sawit penerima melebihi batas maksimum")
	ErrAttackNotFound      = errors.New("tantangan sawit tidak ditemukan")
	ErrAttackAlreadyClosed = errors.New("tantangan sudah diselesaikan")
	ErrSelfAccept          = errors.New("tidak bisa menerima tantangan sendiri")
	ErrAcceptorNoHeight    = errors.New("tinggi sawit penerima harus lebih dari 0")
	ErrChallengerNoHeight  = errors.New("tinggi sawit penantang sudah tidak mencukupi")
)

type GrowResult struct {
	Delta     int32
	NewHeight int32
	Forced    bool
	Rank      int64
}

type TransferResult struct {
	SenderHeight   int32
	ReceiverHeight int32
}

type AttackOutcome struct {
	AttackID         int64
	CreatedAt        time.Time
	ChallengerWon    bool
	ChallengerHeight int32
	AcceptorHeight   int32
	ChallengerRank   int64
	AcceptorRank     int64
	ChallengerRate   float64
	AcceptorRate     float64
	ChallengerName   string
	AcceptorName     string
}

type Service struct {
	db *store.DB
}

func NewService(db *store.DB) *Service {
	return &Service{db: db}
}

// Grow executes the daily sawit growth roll atomically with a FOR UPDATE lock.
func (s *Service) Grow(ctx context.Context, groupID, participantID int64, now time.Time) (GrowResult, error) {
	today := platform.TodayDate(now)
	var res GrowResult

	err := s.db.WithTx(ctx, func(q *store.Queries) error {
		if err := q.EnsureSawitProfile(ctx, participantID); err != nil {
			return err
		}
		prof, err := q.GetSawitProfileForUpdate(ctx, participantID)
		if err != nil {
			return err
		}
		if prof.LastGrowDate != nil && platform.SameDate(*prof.LastGrowDate, today) {
			return ErrAlreadyGrewToday
		}

		var delta int32
		if prof.Height < 0 {
			res.Forced = true
			if prof.Height < -100 {
				delta = 100
			} else {
				delta = -prof.Height // bring straight back to 0
			}
		} else {
			step := int32(rand.IntN(19) + 2) // 2..20 cm
			if rand.Float64() < growProbability {
				delta = step
			} else {
				delta = -step
			}
		}

		newHeight := clampAddInt32(prof.Height, delta)
		updated, err := q.UpdateSawitGrow(ctx, store.UpdateSawitGrowParams{
			ParticipantID: participantID,
			Height:        newHeight,
			LastGrowDate:  &today,
		})
		if err != nil {
			return err
		}
		rank, err := q.GetSawitRank(ctx, store.GetSawitRankParams{
			GroupID:         groupID,
			TargetHeight:    updated.Height,
			TargetUpdatedAt: updated.UpdatedAt,
		})
		if err != nil {
			return err
		}

		res.Delta = delta
		res.NewHeight = updated.Height
		res.Rank = rank
		return nil
	})
	return res, err
}

// Transfer moves amount cm from fromID to toID inside a single transaction,
// locking both rows in ascending participant_id order to prevent deadlocks.
func (s *Service) Transfer(ctx context.Context, fromID, toID int64, amount int32) (TransferResult, error) {
	if fromID == toID {
		return TransferResult{}, ErrSelfTransfer
	}
	if amount <= 0 {
		return TransferResult{}, ErrInvalidAmount
	}

	var res TransferResult
	err := s.db.WithTx(ctx, func(q *store.Queries) error {
		// Ensure both profiles exist in canonical order before locking.
		first, second := min(fromID, toID), max(fromID, toID)
		if err := q.EnsureSawitProfile(ctx, first); err != nil {
			return err
		}
		if err := q.EnsureSawitProfile(ctx, second); err != nil {
			return err
		}

		locked, err := q.ListSawitProfilesForUpdate(ctx, []int64{first, second})
		if err != nil {
			return err
		}
		if len(locked) != 2 {
			return errors.New("profil sawit tidak ditemukan")
		}

		var sender, receiver store.SawitProfile
		for _, p := range locked {
			if p.ParticipantID == fromID {
				sender = p
			} else {
				receiver = p
			}
		}

		if sender.Height < amount {
			return ErrInsufficientHeight
		}
		if receiver.Height > math.MaxInt32-amount {
			return ErrHeightOverflow
		}

		newSender, err := q.UpdateSawitHeight(ctx, store.UpdateSawitHeightParams{
			ParticipantID: fromID,
			Height:        sender.Height - amount,
		})
		if err != nil {
			return err
		}
		newReceiver, err := q.UpdateSawitHeight(ctx, store.UpdateSawitHeightParams{
			ParticipantID: toID,
			Height:        receiver.Height + amount,
		})
		if err != nil {
			return err
		}
		res.SenderHeight = newSender.Height
		res.ReceiverHeight = newReceiver.Height
		return nil
	})
	return res, err
}

// GetProfileAndRank returns a participant's sawit profile and 1-based group rank.
func (s *Service) GetProfileAndRank(ctx context.Context, groupID, participantID int64) (store.GetSawitProfileRow, int64, error) {
	if err := s.db.Queries.EnsureSawitProfile(ctx, participantID); err != nil {
		return store.GetSawitProfileRow{}, 0, err
	}
	prof, err := s.db.Queries.GetSawitProfile(ctx, participantID)
	if err != nil {
		return store.GetSawitProfileRow{}, 0, err
	}
	rank, err := s.db.Queries.GetSawitRank(ctx, store.GetSawitRankParams{
		GroupID:         groupID,
		TargetHeight:    prof.Height,
		TargetUpdatedAt: prof.UpdatedAt,
	})
	return prof, rank, err
}

// CreateAttack records an open challenge after verifying challenger balance.
func (s *Service) CreateAttack(ctx context.Context, groupID, challengerID int64, messageID string, amount int32) error {
	_, err := s.db.Queries.CreateSawitAttack(ctx, store.CreateSawitAttackParams{
		GroupID:      groupID,
		ChallengerID: challengerID,
		MessageID:    messageID,
		AttackSize:   amount,
	})
	return err
}

// AcceptAttack atomically locks the attack and both participant profiles (in
// ascending participant_id order), flips a 50/50 coin, and persists the outcome.
// Note: the acceptor is intentionally allowed to drop below 0 if they lose a bet
// larger than their current height, feeding into the negative-height forced-grow mechanic.
func (s *Service) AcceptAttack(ctx context.Context, groupID, acceptorID int64, messageID string) (AttackOutcome, error) {
	var out AttackOutcome

	err := s.db.WithTx(ctx, func(q *store.Queries) error {
		atk, err := q.GetSawitAttackForUpdate(ctx, store.GetSawitAttackForUpdateParams{
			GroupID:   groupID,
			MessageID: messageID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrAttackNotFound
		}
		if err != nil {
			return err
		}
		if atk.IsAttackerWin != nil {
			return ErrAttackAlreadyClosed
		}
		if atk.ChallengerID == acceptorID {
			return ErrSelfAccept
		}

		first, second := min(atk.ChallengerID, acceptorID), max(atk.ChallengerID, acceptorID)
		if err := q.EnsureSawitProfile(ctx, first); err != nil {
			return err
		}
		if err := q.EnsureSawitProfile(ctx, second); err != nil {
			return err
		}

		locked, err := q.ListSawitProfilesForUpdate(ctx, []int64{first, second})
		if err != nil {
			return err
		}
		if len(locked) != 2 {
			return errors.New("profil peserta tidak lengkap")
		}

		var challenger, acceptor store.SawitProfile
		for _, p := range locked {
			if p.ParticipantID == atk.ChallengerID {
				challenger = p
			} else {
				acceptor = p
			}
		}

		if acceptor.Height <= 0 {
			return fmt.Errorf("%w:%d", ErrAcceptorNoHeight, acceptor.Height)
		}
		if challenger.Height < atk.AttackSize {
			return ErrChallengerNoHeight
		}

		challengerWon := rand.Float64() < 0.5
		rows, err := q.ResolveSawitAttack(ctx, store.ResolveSawitAttackParams{
			ID:            atk.ID,
			AcceptorID:    &acceptorID,
			IsAttackerWin: &challengerWon,
		})
		if err != nil {
			return err
		}
		if rows == 0 {
			return ErrAttackAlreadyClosed
		}

		size := atk.AttackSize
		challenger.AttackTotal++
		acceptor.AttackTotal++
		if challengerWon {
			challenger.Height = clampAddInt32(challenger.Height, size)
			challenger.AttackWin++
			challenger.AttackAcquiredHeight = clampAddInt32(challenger.AttackAcquiredHeight, size)

			acceptor.Height = clampAddInt32(acceptor.Height, -size)
			acceptor.AttackLostHeight = clampAddInt32(acceptor.AttackLostHeight, size)
		} else {
			challenger.Height = clampAddInt32(challenger.Height, -size)
			challenger.AttackLostHeight = clampAddInt32(challenger.AttackLostHeight, size)

			acceptor.Height = clampAddInt32(acceptor.Height, size)
			acceptor.AttackWin++
			acceptor.AttackAcquiredHeight = clampAddInt32(acceptor.AttackAcquiredHeight, size)
		}

		updCh, err := q.ApplySawitAttackOutcome(ctx, store.ApplySawitAttackOutcomeParams{
			ParticipantID:        challenger.ParticipantID,
			Height:               challenger.Height,
			AttackTotal:          challenger.AttackTotal,
			AttackWin:            challenger.AttackWin,
			AttackAcquiredHeight: challenger.AttackAcquiredHeight,
			AttackLostHeight:     challenger.AttackLostHeight,
		})
		if err != nil {
			return err
		}
		updAc, err := q.ApplySawitAttackOutcome(ctx, store.ApplySawitAttackOutcomeParams{
			ParticipantID:        acceptor.ParticipantID,
			Height:               acceptor.Height,
			AttackTotal:          acceptor.AttackTotal,
			AttackWin:            acceptor.AttackWin,
			AttackAcquiredHeight: acceptor.AttackAcquiredHeight,
			AttackLostHeight:     acceptor.AttackLostHeight,
		})
		if err != nil {
			return err
		}

		chRank, err := q.GetSawitRank(ctx, store.GetSawitRankParams{
			GroupID:         groupID,
			TargetHeight:    updCh.Height,
			TargetUpdatedAt: updCh.UpdatedAt,
		})
		if err != nil {
			return err
		}
		acRank, err := q.GetSawitRank(ctx, store.GetSawitRankParams{
			GroupID:         groupID,
			TargetHeight:    updAc.Height,
			TargetUpdatedAt: updAc.UpdatedAt,
		})
		if err != nil {
			return err
		}

		chInfo, err := q.GetSawitProfile(ctx, challenger.ParticipantID)
		if err != nil {
			return err
		}
		acInfo, err := q.GetSawitProfile(ctx, acceptor.ParticipantID)
		if err != nil {
			return err
		}

		out = AttackOutcome{
			AttackID:         atk.ID,
			CreatedAt:        atk.CreatedAt,
			ChallengerWon:    challengerWon,
			ChallengerHeight: updCh.Height,
			AcceptorHeight:   updAc.Height,
			ChallengerRank:   chRank,
			AcceptorRank:     acRank,
			ChallengerRate:   winRatePercent(updCh.AttackWin, updCh.AttackTotal),
			AcceptorRate:     winRatePercent(updAc.AttackWin, updAc.AttackTotal),
			ChallengerName:   chInfo.DisplayName,
			AcceptorName:     acInfo.DisplayName,
		}
		return nil
	})
	return out, err
}

func (s *Service) Leaderboard(ctx context.Context, groupID int64, ascending bool) ([]store.ListSawitLeaderboardDescRow, error) {
	if !ascending {
		return s.db.Queries.ListSawitLeaderboardDesc(ctx, store.ListSawitLeaderboardDescParams{
			GroupID: groupID,
			Limit:   leaderboardLimit,
		})
	}
	ascRows, err := s.db.Queries.ListSawitLeaderboardAsc(ctx, store.ListSawitLeaderboardAscParams{
		GroupID: groupID,
		Limit:   leaderboardLimit,
	})
	if err != nil {
		return nil, err
	}
	out := make([]store.ListSawitLeaderboardDescRow, len(ascRows))
	for i, r := range ascRows {
		out[i] = store.ListSawitLeaderboardDescRow{
			ParticipantID: r.ParticipantID,
			Height:        r.Height,
			UpdatedAt:     r.UpdatedAt,
			DisplayName:   r.DisplayName,
		}
	}
	return out, nil
}

func winRatePercent(wins, total int32) float64 {
	if total <= 0 {
		return 0
	}
	return float64(wins) / float64(total) * 100.0
}

func clampAddInt32(a, b int32) int32 {
	sum := int64(a) + int64(b)
	if sum > math.MaxInt32 {
		return math.MaxInt32
	}
	if sum < math.MinInt32 {
		return math.MinInt32
	}
	return int32(sum)
}
