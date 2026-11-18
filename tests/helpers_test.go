package tests

import (
	"context"
	"time"

	"github.com/MicahParks/keyfunc/v3"

	"media-api/internal/auth"
)

func remoteKeySet(ctx context.Context, url string) (keyfunc.Keyfunc, error) {
	return auth.NewRemoteKeySet(ctx, auth.RemoteKeySetOptions{URL: url, RefreshInterval: time.Hour})
}
