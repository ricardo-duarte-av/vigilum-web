package web

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestIDTokenHint(t *testing.T) {
	b64 := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	cases := map[string]string{
		b64(`{"alg":"RS256"}`) + ".e30.sig":    "",
		b64(`{"alg":"RSA-OAEP"}`) + ".a.b.c.d": "encrypted id_token",
		b64(`{"alg":"HS256"}`) + ".e30.sig":    "HS256",
		"garbage":                              "not a JWT",
	}
	for tok, want := range cases {
		got := idTokenHint(tok)
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("%s: got %q, want containing %q", tok, got, want)
		}
	}
}
