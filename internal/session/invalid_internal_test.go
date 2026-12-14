package session

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/ProtonMail/go-proton-api"
)

func TestIsInvalidSession(t *testing.T) {
	cases := []struct {
		err  error
		want bool
	}{
		{&proton.APIError{Status: http.StatusUnprocessableEntity, Code: proton.AuthRefreshTokenInvalid}, true},
		{&proton.APIError{Status: http.StatusBadRequest, Code: proton.AuthRefreshTokenInvalid}, true},
		// A rejected app version must not cost the saved session.
		{&proton.APIError{Status: http.StatusBadRequest, Code: 5002, Message: "Invalid app version"}, false},
		{&proton.APIError{Status: http.StatusBadRequest, Code: proton.AppVersionBadCode}, false},
		{&proton.APIError{Status: http.StatusTooManyRequests, Code: 2028}, false},
		{fmt.Errorf("wrapped: %w", error(&proton.APIError{Status: http.StatusBadRequest, Code: 5002})), false},
		{fmt.Errorf("dial tcp: connection refused"), false},
	}

	for _, c := range cases {
		if got := isInvalidSession(c.err); got != c.want {
			t.Errorf("isInvalidSession(%v) = %v, want %v", c.err, got, c.want)
		}
	}
}
