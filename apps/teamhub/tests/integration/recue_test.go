package integration_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/proactive"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/reminder"
)

func TestReCueSharesOnlyAuthorizedEvidence(t *testing.T) {
	allowParallelIntegrationTest(t)
	judge := func(context.Context, proactive.EventJudgeRequest) (string, error) {
		return strings.Repeat("Shared instructions. ", 9), nil
	}
	f := newListenerGrantFixture(t, http.NotFound, judge)
	ctx := t.Context()
	now := time.Now()
	daytime := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, time.Local)
	base := proactive.New(f.pool, judge, nil).WithClock(func() time.Time { return daytime })
	if _, err := f.pool.Exec(ctx, "SELECT memory_source.record_proactive_guideline($1,'actor_acme_alice',42,'[]','[]','fixture')", acmeTenant); err != nil {
		t.Fatal(err)
	}
	active := base.WithReCue(proactive.ReCue{OnlyKind: "new_mail", Version: 42})
	send := func(s *proactive.Service, id, kind, want string) {
		t.Helper()
		event := proactive.Event{TenantID: acmeTenant, OwnerActorID: "actor_acme_alice", Source: "gmail", ExternalID: id, Kind: kind, Summary: "Evidence " + id, Grant: &f.grant}
		if out, err := s.HandleEvent(ctx, event); err != nil || out.Skipped != want {
			t.Fatalf("event %s got %q, %v", id, out.Skipped, err)
		}
	}
	send(active, "outside", "calendar", "recue_archived")
	send(active, "outside", "calendar", "already_judged")
	send(active, "one", "new_mail", "")
	send(active, "two", "new_mail", "")
	send(base, "three", "new_mail", "")
	send(base, "four", "new_mail", "")
	deliver := func() {
		t.Helper()
		var id string
		if err := f.pool.QueryRow(ctx, "SELECT id FROM proactive_pending_wakes WHERE room_id=$1 AND delivered_at IS NULL AND source='event' ORDER BY created_at LIMIT 1", f.room).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, err := reminder.Deliver(ctx, f.pool, id, time.Now(), 0); err != nil {
			t.Fatal(err)
		}
	}
	deliver()
	if countRows(t, f.env, "SELECT count(*) FROM proactive_pending_wakes WHERE room_id=$1 AND source='event' AND delivered_at IS NOT NULL", f.room) != 4 ||
		countRows(t, f.env, "SELECT count(DISTINCT message_id) FROM proactive_pending_wakes WHERE room_id=$1 AND source='event'", f.room) != 3 ||
		countRows(t, f.env, "SELECT count(*) FROM messages WHERE room_id=$1 AND body LIKE '%Evidence one%Evidence two%'", f.room) != 1 {
		t.Fatal("delivery lost evidence or mixed modes")
	}
	send(active, "revoked", "new_mail", "")
	send(active, "withdrawn", "new_mail", "")
	f.setGranted(t, false)
	deliver()
	if countRows(t, f.env, "SELECT count(*) FROM messages WHERE room_id=$1 AND body LIKE '%Evidence revoked%'", f.room) != 0 {
		t.Fatal("delivered after revocation")
	}
}
