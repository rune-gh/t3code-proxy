package executor

import "errors"

// ReusedConnectionError reports that a kept-alive upstream connection failed under a
// request before the first response byte. The upstream may have closed the idle connection
// while the request was on its way, or it may have received the request: the two look the
// same from here. The request must not be replayed, and the credential is not at fault.
type ReusedConnectionError struct {
	cause error
}

// NewReusedConnectionError wraps the transport failure of a request on a reused connection.
func NewReusedConnectionError(cause error) error {
	if cause == nil {
		return nil
	}
	return &ReusedConnectionError{cause: cause}
}

func (e *ReusedConnectionError) Error() string {
	return "reused upstream connection failed: " + e.cause.Error()
}

func (e *ReusedConnectionError) Unwrap() error { return e.cause }

// IsReusedConnectionError reports whether err comes from a failed reused connection.
func IsReusedConnectionError(err error) bool {
	_, ok := errors.AsType[*ReusedConnectionError](err)
	return ok
}
