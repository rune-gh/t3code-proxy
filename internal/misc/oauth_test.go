package misc

import "testing"

func TestMalformedOAuthCallbackRedactsInput(t *testing.T) {
	_, err := ParseOAuthCallback("https://localhost:bad/callback?code=sample-code&state=sample-state")
	if err == nil || err.Error() != "invalid callback URL" {
		t.Fatal("expected a callback error without input details")
	}
}
