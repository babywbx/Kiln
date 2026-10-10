//go:build lite

package pull

import (
	"context"
	"net/http"
)

type requestTrace struct{}

func startRequestTrace(ctx context.Context, _ string) (context.Context, requestTrace) {
	return ctx, requestTrace{}
}

func (requestTrace) setHost(string) {}

func (requestTrace) finish(int, error) {}

func injectRequestTrace(context.Context, http.Header) {}
