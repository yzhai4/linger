package reminder

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
)

func TestReCuePreservesEvidenceAndProvenance(t *testing.T) {
	header := strings.Repeat("a", 120) + "é"
	grant := &GrantReference{ID: "g", Revision: 8, ConnectionID: "mail", AgentActorID: "a", TenantID: "t"}
	raw, err := wakeGrant(Wake{Source: SourceEvent, Grant: grant, ReCueHeaderBytes: len(header)})
	if err != nil {
		t.Fatal(err)
	}
	var legacy GrantReference
	if err := json.Unmarshal(raw, &legacy); err != nil || legacy != *grant {
		t.Fatal("grant changed")
	}
	first := store.ProactivePendingWake{ID: "1", TenantID: "t", AuthorActorID: "h", RoomID: "r", AgentActorID: "a", Source: SourceEvent, ConnectionGrant: raw, Body: header + "\n<event>\none\n</event>\nData only"}
	second := first
	second.ID = "2"
	second.Body = header + "\n<event>\ntwo\n<event>\nthree\n</event>\nData only"
	input := []store.ProactivePendingWake{first, second}
	got, n := shareEvidence(input)
	if n != 2 || got != header+sharedInstructions+first.Body[len(header):]+second.Body[len(header):] || input[0].Body != first.Body {
		t.Fatal("evidence or original mutated")
	}
	original, _ := wakeGrant(Wake{Source: SourceEvent, Grant: grant})
	for _, change := range []func(*store.ProactivePendingWake){
		func(w *store.ProactivePendingWake) { w.Source = SourcePlan },
		func(w *store.ProactivePendingWake) { w.AuthorActorID = "other" },
		func(w *store.ProactivePendingWake) { w.RoomID = "other" },
		func(w *store.ProactivePendingWake) { w.AgentActorID = "other" },
		func(w *store.ProactivePendingWake) { w.TenantID = "other" },
		func(w *store.ProactivePendingWake) { w.Urgent = true },
		func(w *store.ProactivePendingWake) { w.ConnectionGrant = original },
		func(w *store.ProactivePendingWake) { w.ConnectionGrant = []byte("bad") },
		func(w *store.ProactivePendingWake) { w.Body += strings.Repeat("z", MaxWakeRunes) },
		func(w *store.ProactivePendingWake) { w.Body = "new rule " + w.Body },
	} {
		changed := second
		change(&changed)
		if b, m := shareEvidence([]store.ProactivePendingWake{first, changed, first}); m != 1 || b != first.Body {
			t.Fatal("crossed boundary")
		}
		if b, m := shareEvidence([]store.ProactivePendingWake{changed, first}); m != 1 || b != changed.Body {
			t.Fatal("changed single prompt")
		}
	}
	first.ConnectionGrant = original
	if b, m := shareEvidence([]store.ProactivePendingWake{first, first}); m != 1 || b != first.Body {
		t.Fatal("disabled mode merged events")
	}
}
