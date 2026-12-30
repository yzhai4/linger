package reminder

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
)

// The boundary comes from the renderer, never from searching the evidence.
// The optional sibling field keeps the grant readable by old workers. An old
// worker safely delivers the full independent prompt stored on every row.
type wakeMetadata struct {
	*GrantReference
	HeaderBytes int `json:"recue_header_bytes,omitempty"`
}

func wakeGrant(w Wake) ([]byte, error) {
	if w.Source != SourceEvent || w.ReCueHeaderBytes <= 0 || w.Grant == nil {
		return json.Marshal(w.Grant)
	}
	return json.Marshal(wakeMetadata{w.Grant, w.ReCueHeaderBytes})
}

const sharedInstructions = "\nJudge each fenced event independently under these same rules. Keep unrelated matters separate."

// shareEvidence takes a contiguous prefix in delivery order after grant
// checks. Never coalesce priorities, owners, rule snapshots or accounts.
func shareEvidence(ready []store.ProactivePendingWake) (string, int) {
	first := ready[0]
	var m wakeMetadata
	if first.Source != SourceEvent || first.Urgent || len(ready) < 2 ||
		first.TrackingItemID.Valid || first.FiredRoutineID.Valid ||
		json.Unmarshal(first.ConnectionGrant, &m) != nil || m.GrantReference == nil ||
		m.HeaderBytes <= len(sharedInstructions) || m.HeaderBytes >= len(first.Body) ||
		!strings.HasPrefix(first.Body[m.HeaderBytes:], "\n<event>\n") {
		return first.Body, 1
	}
	head := first.Body[:m.HeaderBytes]
	body := head + sharedInstructions + first.Body[m.HeaderBytes:]
	n := 1
	for _, next := range ready[1:] {
		if next.Source != SourceEvent || next.Urgent || next.TrackingItemID.Valid || next.FiredRoutineID.Valid ||
			next.TenantID != first.TenantID || next.RoomID != first.RoomID || next.AgentActorID != first.AgentActorID ||
			next.AuthorActorID != first.AuthorActorID || !bytes.Equal(first.ConnectionGrant, next.ConnectionGrant) ||
			!strings.HasPrefix(next.Body, head+"\n<event>\n") {
			break
		}
		tail := next.Body[m.HeaderBytes:]
		if utf8.RuneCountInString(body)+utf8.RuneCountInString(tail) > MaxWakeRunes {
			break
		}
		body += tail
		n++
	}
	if n == 1 {
		return first.Body, 1
	}
	return body, n
}
