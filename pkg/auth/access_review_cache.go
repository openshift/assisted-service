package auth

import (
	"context"
	"sync"
)

// accessReviewCacheKeyType is an unexported context-key type for the
// request-scoped authorization decision cache.
type accessReviewCacheKeyType struct{}

var accessReviewCacheKey accessReviewCacheKeyType

// accessReviewCache memoizes authorization decisions for the lifetime of a
// single request. It bounds the number of AMS AccessReview calls made while
// authorizing many resources in one request (for example a list handler that
// checks every row, or an update check immediately followed by a read check on
// the same object).
//
// It is deliberately NOT shared across requests, so it never delays permission
// revocation: a subsequent request builds a fresh cache and re-consults AMS. See
// the cluster-draft-access-delegation enhancement (Finding 1).
type accessReviewCache struct {
	mu sync.Mutex
	m  map[string]bool
}

// ContextWithAccessReviewCache returns a context carrying a fresh request-scoped
// authorization decision cache. List handlers call this once before authorizing
// their result set so repeated decisions (the same subscription across several
// clusters, or an update check followed by a read check on one object) resolve
// with a single AMS AccessReview instead of one per item.
func ContextWithAccessReviewCache(ctx context.Context) context.Context {
	return context.WithValue(ctx, accessReviewCacheKey, &accessReviewCache{m: make(map[string]bool)})
}

func accessReviewCacheFromContext(ctx context.Context) *accessReviewCache {
	if ctx == nil {
		return nil
	}
	c, _ := ctx.Value(accessReviewCacheKey).(*accessReviewCache)
	return c
}

// memoize returns the cached decision for key, or computes and stores it. When no
// request-scoped cache is present on the context (the common single-resource
// case) it simply calls compute. A compute error is never cached, preserving the
// fail-closed, revoke-immediately behavior.
func (a *AuthzHandler) memoize(ctx context.Context, key string, compute func() (bool, error)) (bool, error) {
	cache := accessReviewCacheFromContext(ctx)
	if cache == nil {
		return compute()
	}

	cache.mu.Lock()
	if v, ok := cache.m[key]; ok {
		cache.mu.Unlock()
		return v, nil
	}
	cache.mu.Unlock()

	v, err := compute()
	if err != nil {
		return false, err
	}

	cache.mu.Lock()
	cache.m[key] = v
	cache.mu.Unlock()
	return v, nil
}
