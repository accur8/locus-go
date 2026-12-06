package model

import "context"

type baseURLKey struct{}

// WithBaseURL attaches the address a client reached the server at, scheme and
// host with no trailing slash ("https://locus2.accur8.net"), for generated
// content that has to name an absolute address.
func WithBaseURL(ctx context.Context, base string) context.Context {
	return context.WithValue(ctx, baseURLKey{}, base)
}

// BaseURLFrom returns the context's base address, or "" when there is none.
func BaseURLFrom(ctx context.Context) string {
	s, _ := ctx.Value(baseURLKey{}).(string)
	return s
}
