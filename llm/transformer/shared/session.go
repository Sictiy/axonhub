package shared

import (
	"context"
)

// sessionContextKey is the key used to store and retrieve the session ID from the context.
type sessionContextKey struct{}

type sessionValue struct {
	id       string
	fallback bool
}

// sessionScopeContextKey is the key used to namespace client-provided session IDs.
type sessionScopeContextKey struct{}

// responsesWebSocketContextKey marks requests received through the downstream
// Responses WebSocket endpoint.
type responsesWebSocketContextKey struct{}

// responsesAPIContextKey marks requests using the OpenAI Responses API.
type responsesAPIContextKey struct{}

// WithSessionID sets the session ID in the context.
// This is essential for features that require cross-request state, such as:
// 1. Prompt Caching: Providers like Anthropic use session/trace IDs to optimize cache hits.
// 2. Tracing: It allows linking the transformation pipeline with the unified tracing system (AH-Trace-Id).
func WithSessionID(ctx context.Context, sessionID string) context.Context {
	return context.WithValue(ctx, sessionContextKey{}, sessionValue{id: sessionID})
}

// WithFallbackSessionID sets an internal session ID that providers may defer to a client cache key.
func WithFallbackSessionID(ctx context.Context, sessionID string) context.Context {
	return context.WithValue(ctx, sessionContextKey{}, sessionValue{id: sessionID, fallback: true})
}

// IsFallbackSessionID reports whether the session ID was assigned as a fallback.
func IsFallbackSessionID(ctx context.Context) bool {
	session, _ := ctx.Value(sessionContextKey{}).(sessionValue)
	return session.fallback
}

// GetSessionID retrieves the session ID from the context.
func GetSessionID(ctx context.Context) (string, bool) {
	session, ok := ctx.Value(sessionContextKey{}).(sessionValue)
	return session.id, ok
}

// WithSessionScope sets a trusted server-side namespace for session-scoped upstream state.
func WithSessionScope(ctx context.Context, scope string) context.Context {
	return context.WithValue(ctx, sessionScopeContextKey{}, scope)
}

// GetSessionScope retrieves the trusted server-side namespace for session-scoped upstream state.
func GetSessionScope(ctx context.Context) (string, bool) {
	scope, ok := ctx.Value(sessionScopeContextKey{}).(string)
	return scope, ok
}

// WithResponsesWebSocket marks a request as originating from the downstream
// Responses WebSocket endpoint.
func WithResponsesWebSocket(ctx context.Context) context.Context {
	return context.WithValue(WithResponsesAPI(ctx), responsesWebSocketContextKey{}, true)
}

// IsResponsesWebSocket reports whether a request originated from the
// downstream Responses WebSocket endpoint.
func IsResponsesWebSocket(ctx context.Context) bool {
	enabled, _ := ctx.Value(responsesWebSocketContextKey{}).(bool)
	return enabled
}

// WithResponsesAPI marks a request as using the OpenAI Responses API.
func WithResponsesAPI(ctx context.Context) context.Context {
	return context.WithValue(ctx, responsesAPIContextKey{}, true)
}

// IsResponsesAPI reports whether a request uses the OpenAI Responses API.
func IsResponsesAPI(ctx context.Context) bool {
	enabled, _ := ctx.Value(responsesAPIContextKey{}).(bool)
	return enabled
}
