package rpc

import (
	"bytes"
	stdlog "log"

	"github.com/rs/zerolog/log"
)

// ListenerErrorLogger emits fixed diagnostics for the net/http server. The
// standard messages can include a peer address, panic value or stack trace.
func ListenerErrorLogger() *stdlog.Logger {
	return stdlog.New(listenerLogWriter{}, "", 0)
}

type listenerLogWriter struct{}

func (listenerLogWriter) Write(message []byte) (int, error) {
	switch {
	case bytes.HasPrefix(message, []byte("http: TLS handshake error")):
		log.Debug().Msg("RPC TLS handshake failed")
	case bytes.HasPrefix(message, []byte("http: panic serving")),
		bytes.HasPrefix(message, []byte("http2: panic serving")):
		log.Error().Msg("RPC handler panicked")
	default:
		log.Warn().Msg("RPC listener reported an error")
	}
	return len(message), nil
}
