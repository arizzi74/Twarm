package codexadapter

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestVerifyTurnCompletionsMatchesAllPagesWithoutItems(t *testing.T) {
	client, fake := newFake(t)
	initialize(t, client, fake)
	done := make(chan error, 1)
	go func() { done <- client.VerifyTurnCompletions(t.Context(), "thread", []string{"older", "newest"}) }()
	for i, reply := range []string{
		`{"data":[{"id":"newest","status":"failed","startedAt":20,"completedAt":30}],"nextCursor":"older-page"}`,
		`{"data":[{"id":"older","status":"interrupted","startedAt":10,"completedAt":19}],"nextCursor":"unneeded"}`,
	} {
		request := fake.next(t)
		p := params(t, request)
		if method(t, request) != "thread/turns/list" || string(p["itemsView"]) != `"notLoaded"` || string(p["threadId"]) != `"thread"` ||
			string(p["sortDirection"]) != `"desc"` || string(p["limit"]) != "32" || string(p["cursor"]) != []string{"", `"older-page"`}[i] {
			t.Fatalf("unexpected completion check: %s", request["params"])
		}
		fake.respond(t, request, json.RawMessage(reply))
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestVerifyTurnCompletionsRejectsMissingOrAmbiguousEvidence(t *testing.T) {
	for name, reply := range map[string]string{
		"empty":       `{"data":[]}`,
		"wrong turn":  `{"data":[{"id":"other","status":"completed","startedAt":1,"completedAt":2}]}`,
		"unfinished":  `{"data":[{"id":"turn","status":"inProgress","startedAt":1,"completedAt":2}]}`,
		"unknown":     `{"data":[{"id":"turn","status":"future","startedAt":1,"completedAt":2}]}`,
		"no end":      `{"data":[{"id":"turn","status":"completed","startedAt":1}]}`,
		"bad time":    `{"data":[{"id":"turn","status":"completed","startedAt":3,"completedAt":2}]}`,
		"future time": `{"data":[{"id":"turn","status":"completed","startedAt":1,"completedAt":9999999999}]}`,
		"two IDs":     `{"data":[{"id":"unknown","id":"turn","status":"completed","startedAt":1,"completedAt":2}]}`,
		"two turns":   `{"data":[{"id":"turn","status":"completed","startedAt":1,"completedAt":2},{"id":"turn","status":"failed","startedAt":1,"completedAt":2}]}`,
		"two pages":   `{"data":[],"data":[{"id":"turn","status":"completed","startedAt":1,"completedAt":2}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			client, fake := newFake(t)
			initialize(t, client, fake)
			done := make(chan error, 1)
			go func() { done <- client.VerifyTurnCompletions(t.Context(), "thread", []string{"turn"}) }()
			fake.respond(t, fake.next(t), json.RawMessage(reply))
			if err := <-done; !errors.Is(err, errTurnCompletion) {
				t.Fatalf("invalid proof: %v", err)
			}
		})
	}
}

func TestVerifyTurnCompletionsRejectsCursorLoop(t *testing.T) {
	client, fake := newFake(t)
	initialize(t, client, fake)
	done := make(chan error, 1)
	go func() { done <- client.VerifyTurnCompletions(t.Context(), "thread", []string{"turn"}) }()
	for _, id := range []string{"other", "another"} {
		fake.respond(t, fake.next(t), map[string]any{"data": []any{map[string]any{"id": id, "status": "completed"}}, "nextCursor": "loop"})
	}
	if err := <-done; !errors.Is(err, errTurnCompletion) {
		t.Fatalf("cursor loop: %v", err)
	}
}
