package main

import (
	"github.com/pocketbase/pocketbase/core"

	"github.com/xxxbrian/emby-auth-gateway/internal/gateway"
)

// trustedProxyFromSettings exposes the app's in-memory PocketBase
// trustedProxy settings to the gateway, so /emby derives the client IP with
// the same switch as PocketBase's RealIP on the admin surface. Settings saved
// through the PocketBase dashboard take effect on the next request.
func trustedProxyFromSettings(app core.App) func() gateway.TrustedProxy {
	return func() gateway.TrustedProxy {
		settings := app.Settings()
		if settings == nil {
			return gateway.TrustedProxy{}
		}
		return gateway.TrustedProxy{
			Headers:       append([]string(nil), settings.TrustedProxy.Headers...),
			UseLeftmostIP: settings.TrustedProxy.UseLeftmostIP,
		}
	}
}
