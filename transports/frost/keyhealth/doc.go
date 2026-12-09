// Package keyhealth adds cross-request memory to Bifrost's API-key rotation.
//
// Bifrost's open-source core already rotates keys *within one request*: a failed
// attempt is classified (see schemas.FailureClass) and the key is excluded for the
// rest of that request. What it forgets is the next request: a revoked key, an
// account out of credit or a rate-limited key is rediscovered by every new request,
// each paying one wasted upstream call (and, for rate limits, a backoff).
//
// This package fills that gap using only extension points of the open-source core:
//
//   - Tracker      remembers which keys are "held" (temporarily unusable) and for how
//     long, with exponential back-off and a half-open probe once the hold expires.
//   - Tracker.Filter   is a schemas.KeyPoolFilter: it vetoes held keys before every
//     key draw.
//   - Tracker.Selector is a schemas.KeySelector: it picks a key by weighted
//     rendezvous hashing of a request "affinity key", so requests sharing a prompt
//     prefix land on the same API key and hit the provider's prompt cache.
//   - Plugin       is a schemas.LLMPlugin: it computes the affinity key before routing
//     and feeds the tracker from the attempt trail after each request.
//
// Nothing here reads provider secrets: keys are identified by their Bifrost key ID.
package keyhealth
