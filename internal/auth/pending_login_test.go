package auth

import (
	"bytes"
	"testing"
)

func TestPendingLoginIsSealedWithItsSecretKindAndColumn(t *testing.T) {
	store := &cassandraPendingLogins{kind: "client-sso", serverKey: "server"}
	sealed, err := store.seal("secret", "result", []byte("api-token"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sealed, []byte("api-token")) {
		t.Fatal("the stored value contains the API token")
	}
	if plain, err := store.open("secret", "result", sealed); err != nil || string(plain) != "api-token" {
		t.Fatalf("open = %q, %v", plain, err)
	}
	other := &cassandraPendingLogins{kind: "oidc-state", serverKey: "server"}
	// The secret is in the URLs of access logs: with a backup, it must not be enough.
	logReader := &cassandraPendingLogins{kind: "client-sso"}
	for name, open := range map[string]func() ([]byte, error){
		"another secret": func() ([]byte, error) { return store.open("other", "result", sealed) },
		"another column": func() ([]byte, error) { return store.open("secret", "request", sealed) },
		"another kind":   func() ([]byte, error) { return other.open("secret", "result", sealed) },
		"no server key":  func() ([]byte, error) { return logReader.open("secret", "result", sealed) },
		"truncated":      func() ([]byte, error) { return store.open("secret", "result", sealed[:5]) },
	} {
		if _, err := open(); err == nil {
			t.Errorf("%s opened the stored value", name)
		}
	}
	if store.keyHash("secret") == other.keyHash("secret") {
		t.Error("two kinds of login share a row")
	}
}
