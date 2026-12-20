// Package reqctx carries the request correlation ID across packages without
// importing the HTTP server package.
package reqctx

import "context"

type key struct{}

// WithRequestID returns a context carrying the correlation ID.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, key{}, id)
}

// RequestID returns the correlation ID, or "" when there is none.
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(key{}).(string)
	return id
}
