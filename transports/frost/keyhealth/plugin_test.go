package keyhealth

import (
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

func chatReq(model string, msgs ...schemas.ChatMessage) *schemas.BifrostRequest {
	return &schemas.BifrostRequest{ChatRequest: &schemas.BifrostChatRequest{Model: model, Input: msgs}}
}

func msg(role schemas.ChatMessageRole, text string) schemas.ChatMessage {
	return schemas.ChatMessage{Role: role, Content: &schemas.ChatMessageContent{ContentStr: &text}}
}

func TestAffinityKeyIgnoresUserMessagesWhenThereIsASystemPrompt(t *testing.T) {
	a := AffinityKey(chatReq("m", msg("system", "You translate."), msg("user", "one")))
	b := AffinityKey(chatReq("m", msg("system", "You translate."), msg("user", "two")))
	if a == "" || a != b {
		t.Fatalf("requests sharing a system prompt must share an affinity key: %q vs %q", a, b)
	}
}

func TestAffinityKeyDiffersPerModelAndPrompt(t *testing.T) {
	base := AffinityKey(chatReq("m", msg("system", "S")))
	if AffinityKey(chatReq("other", msg("system", "S"))) == base {
		t.Fatal("a different model must change the key")
	}
	if AffinityKey(chatReq("m", msg("system", "T"))) == base {
		t.Fatal("a different system prompt must change the key")
	}
}

func TestAffinityKeyFallsBackToTheFirstUserMessage(t *testing.T) {
	a := AffinityKey(chatReq("m", msg("user", "hello")))
	b := AffinityKey(chatReq("m", msg("user", "hello"), msg("assistant", "hi"), msg("user", "more")))
	c := AffinityKey(chatReq("m", msg("user", "other")))
	if a == "" || a != b {
		t.Fatalf("a conversation keeps the key of its first user message: %q vs %q", a, b)
	}
	if a == c {
		t.Fatal("different first user messages must differ")
	}
}

func TestAffinityKeyIsEmptyWithoutCacheablePrefix(t *testing.T) {
	if AffinityKey(&schemas.BifrostRequest{}) != "" {
		t.Fatal("a request with no chat/responses payload has no affinity key")
	}
	if AffinityKey(nil) != "" {
		t.Fatal("nil request")
	}
}

func TestPreRequestHookStampsTheContextOnce(t *testing.T) {
	p := NewPlugin(NewTracker(DefaultConfig()), PluginOptions{Affinity: true})
	ctx := bifrostCtx()
	_ = p.PreRequestHook(ctx, chatReq("m", msg("system", "S")))
	got, _ := ctx.Value(AffinityContextKey).(string)
	if got == "" {
		t.Fatal("affinity key not stored")
	}
	// An existing key (from a caller) is preserved.
	ctx2 := bifrostCtx()
	ctx2.SetValue(AffinityContextKey, "caller-chosen")
	_ = p.PreRequestHook(ctx2, chatReq("m", msg("system", "S")))
	if v, _ := ctx2.Value(AffinityContextKey).(string); v != "caller-chosen" {
		t.Fatalf("an existing affinity key must be kept, got %q", v)
	}
}

func TestAffinityDisabledLeavesTheContextAlone(t *testing.T) {
	p := NewPlugin(NewTracker(DefaultConfig()), PluginOptions{Affinity: false})
	ctx := bifrostCtx()
	_ = p.PreRequestHook(ctx, chatReq("m", msg("system", "S")))
	if v, _ := ctx.Value(AffinityContextKey).(string); v != "" {
		t.Fatal("affinity disabled: nothing must be stored")
	}
}

// trailCtx builds a context carrying an attempt trail like the one core records.
func trailCtx(trail []schemas.KeyAttemptRecord, selectedKeyID string, fallbackIndex int) *schemas.BifrostContext {
	ctx := bifrostCtx()
	ctx.SetValue(schemas.BifrostContextKeyAttemptTrail, trail)
	ctx.SetValue(schemas.BifrostContextKeySelectedKeyID, selectedKeyID)
	ctx.SetValue(schemas.BifrostContextKeyFallbackIndex, fallbackIndex)
	return ctx
}

func errFor(model string) *schemas.BifrostError {
	e := &schemas.BifrostError{}
	e.ExtraFields.ResolvedModelUsed = model
	return e
}

func respFor(model string) *schemas.BifrostResponse {
	r := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{}}
	r.ChatResponse.ExtraFields.ResolvedModelUsed = model
	return r
}

func TestPostLLMHookHoldsFailedKeysAndReleasesTheServingOne(t *testing.T) {
	c := newClock()
	tracker := newTestTracker(c)
	p := NewPlugin(tracker, PluginOptions{})

	trail := []schemas.KeyAttemptRecord{
		{Attempt: 1, KeyID: "bad", FailureClass: schemas.FailureClassCredential},
		{Attempt: 2, KeyID: "slow", FailureClass: schemas.FailureClassRateLimit, RetryAfter: 20_000},
		{Attempt: 3, KeyID: "good"},
	}
	_, _, _ = p.PostLLMHook(trailCtx(trail, "good", 0), respFor("m"), nil)

	if !tracker.IsHeld("bad", "m") || !tracker.IsHeld("bad", "other-model") {
		t.Fatal("a rejected credential must hold the whole key")
	}
	if !tracker.IsHeld("slow", "m") {
		t.Fatal("a rate-limited key must be held for the model")
	}
	if tracker.IsHeld("good", "m") {
		t.Fatal("the key that served the request must not be held")
	}
	c.Advance(21 * time.Second)
	if tracker.IsHeld("slow", "m") {
		t.Fatal("the hold must follow the provider's Retry-After (20s)")
	}
}

func TestPostLLMHookProcessesAttemptsOnlyOncePerRequest(t *testing.T) {
	c := newClock()
	tracker := newTestTracker(c)
	p := NewPlugin(tracker, PluginOptions{})
	ctx := trailCtx([]schemas.KeyAttemptRecord{{Attempt: 1, KeyID: "k", FailureClass: schemas.FailureClassRateLimit}}, "", 0)

	// A stream calls the hook once per chunk.
	for i := 0; i < 5; i++ {
		_, _, _ = p.PostLLMHook(ctx, respFor("m"), nil)
	}
	c.Advance(6 * time.Second) // the 5s base hold is over
	if tracker.IsHeld("k", "m") {
		t.Fatal("processing the same trail repeatedly must not escalate the hold")
	}
}

func TestPostLLMHookSkipsModelScopedHoldsAfterAFallback(t *testing.T) {
	tracker := newTestTracker(newClock())
	p := NewPlugin(tracker, PluginOptions{})
	trail := []schemas.KeyAttemptRecord{
		{Attempt: 1, KeyID: "rl", FailureClass: schemas.FailureClassRateLimit},
		{Attempt: 2, KeyID: "dead", FailureClass: schemas.FailureClassCredential},
	}
	// fallbackIndex 1: the model name may belong to the fallback route, not to these attempts.
	_, _, _ = p.PostLLMHook(trailCtx(trail, "", 1), respFor("fallback-model"), nil)
	if tracker.IsHeld("rl", "fallback-model") {
		t.Fatal("a per-model hold must not be recorded when the model cannot be attributed")
	}
	if !tracker.IsHeld("dead", "anything") {
		t.Fatal("a credential failure covers every model, so it is safe to record")
	}
}

func TestPostLLMHookLearnsFromAFullyFailedRequest(t *testing.T) {
	tracker := newTestTracker(newClock())
	p := NewPlugin(tracker, PluginOptions{})
	trail := []schemas.KeyAttemptRecord{{Attempt: 1, KeyID: "k1", FailureClass: schemas.FailureClassQuota}}
	_, _, _ = p.PostLLMHook(trailCtx(trail, "", 0), nil, errFor("m"))
	if !tracker.IsHeld("k1", "m") {
		t.Fatal("failures must be learned even when the request as a whole failed")
	}
}
