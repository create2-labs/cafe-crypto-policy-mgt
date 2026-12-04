package app

import (
	"bytes"
	"errors"
	"io"
	"net/http"
)

// maxRequestBodyBytes is the largest request body CPM accepts. It is a power of
// two of at least four times the largest body the frontend sends to CPM (the
// signed POST /policies with its payload and signed_message).
const maxRequestBodyBytes int64 = 1 << 15

// withRequestBodyLimit returns the outermost handler that refuses a request
// body larger than maxRequestBodyBytes before authentication runs. It buffers
// the body so that every later reader sees the same bytes.
func withRequestBodyLimit(next http.Handler, obs *authObservability) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil || r.Body == http.NoBody {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBodyBytes))
		_ = r.Body.Close()
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				obs.writeAuthError(w, r, http.StatusRequestEntityTooLarge, errCodeRequestBodyTooLarge, errMsgRequestBodyTooLarge, nil)
				return
			}
			obs.writeAuthError(w, r, http.StatusBadRequest, errCodeRequestBodyUnreadable, errMsgRequestBodyUnreadable, nil)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		next.ServeHTTP(w, r)
	})
}
