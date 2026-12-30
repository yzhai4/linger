package proactive

import (
	"context"
	"errors"
	"time"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/reminder"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
)

// ReCue applies an optional explicit kind restriction to a specific rule
// revision. Without one, all evidence is retained for AnotherMe to judge.
type ReCue struct {
	OnlyKind string
	Version  int
}

// WithReCue opts the producer into evidence selection and shared event prompts.
func (s *Service) WithReCue(policy ReCue) *Service {
	enabled := *s
	enabled.recue = &policy
	return &enabled
}

func (r *ReCue) excludes(event Event, version int, now time.Time) bool {
	return r != nil && r.OnlyKind != "" && r.Version > 0 && r.Version == version &&
		event.Kind != "" && event.Kind != r.OnlyKind && !isUrgentEvent(event, now)
}

// Archive only under the same authority and rule generation. A changed
// guideline sends the event back through the regular evidence path.
func (s *Service) archive(ctx context.Context, owner Owner, event Event, c Candidate) (Outcome, error) {
	out := Outcome{Candidate: c}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := store.New(tx)
	if err := event.Grant.Check(ctx, q); errors.Is(err, reminder.ErrGrantRevoked) {
		out.Skipped = "authorization_revoked"
		return out, nil
	} else if err != nil {
		return out, err
	}
	chat, err := q.GetAnotherMeChat(ctx, store.GetAnotherMeChatParams{TenantID: owner.TenantID, HumanActorID: owner.ActorID})
	if err != nil {
		return out, err
	}
	if !chat.RoomID.Valid || event.Grant.TenantID != owner.TenantID || event.Grant.AgentActorID != chat.AgentActorID {
		return out, reminder.ErrGrantRevoked
	}
	v, _, err := reminder.ReadGuideline(ctx, q, owner.TenantID, owner.ActorID)
	if err != nil || !s.recue.excludes(event, v, s.now()) {
		return out, err
	}
	if err := record(ctx, q, owner, c, false); err != nil {
		return out, err
	}
	out.Skipped = "recue_archived"
	return out, tx.Commit(ctx)
}
