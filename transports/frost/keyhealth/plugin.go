package keyhealth

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
)

// PluginName is the name under which the plugin registers in Bifrost.
const PluginName = "ai-frost-key-health"

// observedContextKey marks a request whose attempt trail has already been fed to the
// tracker. PostLLMHook runs once per streamed chunk; the trail is complete as soon as
// the first chunk arrives, so it must be processed only once.
const observedContextKey schemas.BifrostContextKey = "ai-frost-key-health-observed"

// maxHashedPrefix bounds how much of a message is hashed: enough to tell prompts
// apart, bounded so a huge prompt costs nothing.
const maxHashedPrefix = 2000

// PluginOptions configures a Plugin.
type PluginOptions struct {
	// Affinity enables computing the per-request affinity key that Selector uses.
	Affinity bool
	// Logger receives debug messages; nil disables logging.
	Logger schemas.Logger
}

// Plugin is a schemas.LLMPlugin with two jobs:
//
//  1. before routing (PreRequestHook) it stamps the request with its affinity key;
//  2. after the request (PostLLMHook) it turns the attempt trail into tracker updates:
//     every failed attempt holds its key as the failure class dictates, and the key
//     that finally served the request is released.
type Plugin struct {
	tracker *Tracker
	opts    PluginOptions
}

// NewPlugin builds the plugin around tracker.
func NewPlugin(tracker *Tracker, opts PluginOptions) *Plugin {
	return &Plugin{tracker: tracker, opts: opts}
}

// GetName implements schemas.BasePlugin.
func (p *Plugin) GetName() string { return PluginName }

// Cleanup implements schemas.BasePlugin. There is nothing to release.
func (p *Plugin) Cleanup() error { return nil }

// PreRequestHook implements schemas.LLMPlugin. It never fails a request: errors from
// this hook are non-blocking in Bifrost anyway, and affinity is only an optimisation.
func (p *Plugin) PreRequestHook(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) error {
	if !p.opts.Affinity || ctx == nil || req == nil {
		return nil
	}
	// Respect an affinity key a caller or another plugin already chose.
	if existing, _ := ctx.Value(AffinityContextKey).(string); existing != "" {
		return nil
	}
	if key := AffinityKey(req); key != "" {
		ctx.SetValue(AffinityContextKey, key)
	}
	return nil
}

// PreLLMHook implements schemas.LLMPlugin as a pass-through.
func (p *Plugin) PreLLMHook(_ *schemas.BifrostContext, req *schemas.BifrostRequest) (*schemas.BifrostRequest, *schemas.LLMPluginShortCircuit, error) {
	return req, nil, nil
}

// PostLLMHook implements schemas.LLMPlugin: it learns from the attempt trail.
func (p *Plugin) PostLLMHook(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError, error) {
	if ctx == nil {
		return resp, bifrostErr, nil
	}
	if done, _ := ctx.Value(observedContextKey).(bool); done {
		return resp, bifrostErr, nil
	}
	ctx.SetValue(observedContextKey, true)

	model := resolvedModel(resp, bifrostErr)
	// Per-model holds are only trustworthy when a single route served the request: the
	// trail does not record which model each attempt used, so after a fallback to
	// another provider/model the model name could belong to a different attempt.
	fallbackIndex := bifrost.GetIntFromContext(ctx, schemas.BifrostContextKeyFallbackIndex)
	modelKnown := model != "" && fallbackIndex == 0

	trail, _ := ctx.Value(schemas.BifrostContextKeyAttemptTrail).([]schemas.KeyAttemptRecord)
	for _, rec := range trail {
		if rec.FailureClass == "" {
			continue
		}
		if !modelKnown && !rec.FailureClass.CoversAllModels() {
			continue // cannot scope a per-model hold: better no hold than a wrong one
		}
		p.tracker.RecordFailure(rec.KeyID, model, rec.FailureClass, time.Duration(rec.RetryAfter)*time.Millisecond)
		p.logf("held key %s (%s) after a %s failure", rec.KeyName, rec.KeyID, rec.FailureClass)
	}

	if bifrostErr == nil && modelKnown {
		if served, _ := ctx.Value(schemas.BifrostContextKeySelectedKeyID).(string); served != "" {
			p.tracker.RecordSuccess(served, model)
		}
	}
	return resp, bifrostErr, nil
}

func (p *Plugin) logf(format string, args ...any) {
	if p.opts.Logger != nil {
		p.opts.Logger.Debug(format, args...)
	}
}

// resolvedModel returns the model the provider actually served (or refused).
func resolvedModel(resp *schemas.BifrostResponse, err *schemas.BifrostError) string {
	if resp != nil {
		if ef := resp.GetExtraFields(); ef != nil && ef.ResolvedModelUsed != "" {
			return ef.ResolvedModelUsed
		}
	}
	if err != nil {
		return err.ExtraFields.ResolvedModelUsed
	}
	return ""
}

// AffinityKey computes the affinity key of a request: a short hash of the part of the
// prompt a provider can cache.
//
// Providers cache the longest common PREFIX (tools, then system prompt, then
// messages), so the key is built from what stays stable over a conversation or a
// batch of similar calls: the model, the system/developer prompt, and the tool
// names. The first user message is used only when there is no system prompt:
// otherwise requests sharing a system prompt (a translation batch, say) would be
// scattered over different keys and lose the shared cache.
//
// It returns "" for requests that have no cacheable prefix (embeddings, listing
// models, ...), which makes Selector fall back to the stock weighted-random draw.
func AffinityKey(req *schemas.BifrostRequest) string {
	if req == nil {
		return ""
	}
	switch {
	case req.ChatRequest != nil:
		return chatAffinityKey(req.ChatRequest)
	case req.ResponsesRequest != nil:
		return responsesAffinityKey(req.ResponsesRequest)
	}
	return ""
}

func chatAffinityKey(cr *schemas.BifrostChatRequest) string {
	var system strings.Builder
	var firstUser string
	for _, m := range cr.Input {
		text := messageText(m.Content)
		switch m.Role {
		case schemas.ChatMessageRoleSystem, schemas.ChatMessageRoleDeveloper:
			system.WriteString(text)
			system.WriteByte('\n')
		case schemas.ChatMessageRoleUser:
			if firstUser == "" {
				firstUser = text
			}
		}
	}
	var tools strings.Builder
	if cr.Params != nil {
		for _, t := range cr.Params.Tools {
			if t.Function != nil {
				tools.WriteString(t.Function.Name)
				tools.WriteByte(',')
			}
		}
	}
	prefix := system.String()
	if strings.TrimSpace(prefix) == "" {
		prefix = firstUser
	}
	if prefix == "" && tools.Len() == 0 {
		return ""
	}
	return hashParts(cr.Model, tools.String(), prefix)
}

func responsesAffinityKey(rr *schemas.BifrostResponsesRequest) string {
	if rr.Params == nil || rr.Params.Instructions == nil || strings.TrimSpace(*rr.Params.Instructions) == "" {
		return ""
	}
	return hashParts(rr.Model, "", *rr.Params.Instructions)
}

// messageText flattens a chat message content (plain string or content blocks) to the
// text a provider would tokenize; non-text blocks contribute only their type.
func messageText(c *schemas.ChatMessageContent) string {
	if c == nil {
		return ""
	}
	if c.ContentStr != nil {
		return *c.ContentStr
	}
	var b strings.Builder
	for _, blk := range c.ContentBlocks {
		if blk.Text != nil {
			b.WriteString(*blk.Text)
		} else {
			b.WriteString("[" + string(blk.Type) + "]")
		}
	}
	return b.String()
}

// hashParts hashes the model, the tool names and (a bounded prefix of) the prompt,
// separated so ("ab","c") and ("a","bc") differ. 64 bits of SHA-256 are plenty to
// tell prompts apart.
func hashParts(model, tools, prefix string) string {
	if len(prefix) > maxHashedPrefix {
		prefix = prefix[:maxHashedPrefix]
	}
	sum := sha256.Sum256([]byte(model + "\x00" + tools + "\x00" + prefix))
	return hex.EncodeToString(sum[:8])
}
