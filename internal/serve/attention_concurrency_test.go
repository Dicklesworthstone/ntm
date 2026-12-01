package serve

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"

	"github.com/Dicklesworthstone/ntm/internal/state"
)

func TestConcurrentAttentionActionsPreserveEachOtherAndAudit(t *testing.T) {
	srv, store := setupTestServer(t)
	cursor := appendServeTestAttentionEvent(t, store, "overlapping operator actions")
	actions := []string{"pin", "mute", "acknowledge", "escalate"}
	start := make(chan struct{})
	results := make(chan *httptest.ResponseRecorder, len(actions))
	for _, action := range actions {
		go func() {
			<-start
			body := fmt.Sprintf(`{"action":%q}`, action)
			req := newAttentionStateRequest(http.MethodPost, cursor, body, action, action, RoleOperator)
			rec := httptest.NewRecorder()
			srv.handleAttentionItemStateV1(rec, req)
			results <- rec
		}()
	}
	close(start)
	for range actions {
		rec := <-results
		if rec.Code != http.StatusOK {
			t.Errorf("mutation status %d: %s", rec.Code, rec.Body.String())
		}
	}
	item, err := store.GetAttentionItemStateByCursor(cursor)
	if err != nil || item == nil {
		t.Fatalf("read final state: %+v, %v", item, err)
	}
	if item.HandledThroughCursor != cursor || !item.Pinned || !item.Muted || item.State != state.AttentionStateAcknowledged || item.OverridePriority != "critical" {
		t.Fatalf("concurrent actions lost an operator decision: %+v", item)
	}
	history, err := store.GetAuditHistory("attention_item", item.ItemKey, len(actions))
	if err != nil || len(history) != len(actions) {
		t.Fatalf("audit history: %+v, %v", history, err)
	}
	sort.Slice(history, func(i, j int) bool { return history[i].ID < history[j].ID })
	for i := 1; i < len(history); i++ {
		if history[i].PreviousState != history[i-1].NewState {
			t.Fatalf("audit events %d and %d disagree about committed state:\n%s\n%s",
				history[i-1].ID, history[i].ID, history[i-1].NewState, history[i].PreviousState)
		}
	}
	last, err := json.Marshal(item)
	if err != nil || string(last) != history[len(history)-1].NewState {
		t.Fatalf("last audited state differs from durable state: %s, %v", last, err)
	}
}
