package observability

import (
	"net/url"
	"strings"
	"time"

	"github.com/getsentry/sentry-go"
)

// InitSentry configures error reporting only when a DSN is supplied.
func InitSentry(dsn string) error {
	if strings.TrimSpace(dsn) == "" {
		return nil
	}
	return sentry.Init(sentry.ClientOptions{
		Dsn: dsn,
		BeforeSend: func(event *sentry.Event, _ *sentry.EventHint) *sentry.Event {
			if event.Request == nil {
				return event
			}
			event.Request.Data = ""
			event.Request.QueryString = ""
			event.Request.Cookies = ""
			event.Request.Env = nil
			for key := range event.Request.Headers {
				switch strings.ToLower(key) {
				case "authorization", "proxy-authorization", "cookie", "set-cookie",
					"api-key", "x-api-key", "x-auth-token", "x-access-token", "x-refresh-token":
					delete(event.Request.Headers, key)
				}
			}
			if parsed, err := url.Parse(event.Request.URL); err == nil {
				parsed.RawQuery = ""
				parsed.ForceQuery = false
				event.Request.URL = parsed.String()
			}
			return event
		},
	})
}

// Flush sends queued events before process shutdown.
func Flush() bool {
	return sentry.Flush(2 * time.Second)
}
