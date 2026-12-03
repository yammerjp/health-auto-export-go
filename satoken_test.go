package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

const almanacSub = "system:serviceaccount:app:almanac"

func newSAKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

type claims struct {
	iss, sub, aud string
	exp           time.Time
}

func signSA(t *testing.T, key *rsa.PrivateKey, c claims) string {
	t.Helper()
	if c.iss == "" {
		c.iss = k8sIssuer
	}
	if c.sub == "" {
		c.sub = almanacSub
	}
	if c.aud == "" {
		c.aud = "health-auto-export"
	}
	if c.exp.IsZero() {
		c.exp = time.Now().Add(10 * time.Minute)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		t.Fatal(err)
	}
	tok, err := jwt.Signed(signer).Claims(jwt.Claims{
		Issuer: c.iss, Subject: c.sub, Audience: jwt.Audience{c.aud},
		Expiry: jwt.NewNumericDate(c.exp), IssuedAt: jwt.NewNumericDate(time.Now()),
	}).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func newVerifier(t *testing.T, key *rsa.PrivateKey) *SATokenVerifier {
	t.Helper()
	v, err := NewSATokenVerifier("health-auto-export", map[string]string{almanacSub: "almanac"},
		&oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{key.Public()}})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestSATokenVerify(t *testing.T) {
	key := newSAKey(t)
	v := newVerifier(t, key)
	ctx := t.Context()

	if name, _, err := v.Verify(ctx, signSA(t, key, claims{})); err != nil || name != "almanac" {
		t.Fatalf("正しい token が通らない: %q %v", name, err)
	}
	bad := map[string]string{
		"aud が違う":    signSA(t, key, claims{aud: "browser-broker"}),
		"iss が違う":    signSA(t, key, claims{iss: "https://evil.example"}),
		"期限切れ":       signSA(t, key, claims{exp: time.Now().Add(-2 * time.Minute)}),
		"許可表に無い sub": signSA(t, key, claims{sub: "system:serviceaccount:app:other"}),
		"別の鍵の署名":     signSA(t, newSAKey(t), claims{}),
		"JWT でない":    "sk-static",
	}
	for why, tok := range bad {
		if name, _, err := v.Verify(ctx, tok); err == nil {
			t.Errorf("%s: 通ってしまった(%s)", why, name)
		}
	}
}

func TestSATokenAudienceRequired(t *testing.T) {
	if _, err := NewSATokenVerifier("", nil, &oidc.StaticKeySet{}); err == nil {
		t.Fatal("audience が空でも作れてしまう")
	}
}

func TestParseSACallers(t *testing.T) {
	got, err := ParseSACallers(" system:serviceaccount:app:almanac=almanac , system:serviceaccount:agents:x=y")
	if err != nil || got[almanacSub] != "almanac" || got["system:serviceaccount:agents:x"] != "y" || len(got) != 2 {
		t.Fatalf("got %v %v", got, err)
	}
	for _, spec := range []string{"almanac=almanac", "system:serviceaccount:app:almanac=", "system:serviceaccount:app:default=x"} {
		if _, err := ParseSACallers(spec); err == nil {
			t.Errorf("%q が通ってしまった", spec)
		}
	}
}

// 読みは SA token(Bearer)か READ_TOKEN(api-key)、書きは WRITE_TOKEN だけ。DB は使わない
func TestReadAndWriteAuth(t *testing.T) {
	key := newSAKey(t)
	s := &Server{readToken: "sk-read", writeToken: "sk-write", readSA: newVerifier(t, key)}
	ok := func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }
	call := func(h http.HandlerFunc, headers map[string]string) int {
		req := httptest.NewRequest("GET", "/api/workouts", nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h(rec, req)
		return rec.Code
	}
	read, write := s.requireReadAuth(ok), s.requireWriteAuth(ok)
	cases := []struct {
		name    string
		h       http.HandlerFunc
		headers map[string]string
		want    int
	}{
		{"読み: SA token", read, map[string]string{"Authorization": "Bearer " + signSA(t, key, claims{})}, 200},
		{"読み: 別の受け手向けの SA token", read, map[string]string{"Authorization": "Bearer " + signSA(t, key, claims{aud: "shoninbox"})}, 401},
		{"読み: READ_TOKEN", read, map[string]string{"api-key": "sk-read"}, 200},
		{"読み: WRITE_TOKEN では読めない", read, map[string]string{"api-key": "sk-write"}, 401},
		{"読み: 何も無い", read, nil, 401},
		{"書き: WRITE_TOKEN", write, map[string]string{"api-key": "sk-write"}, 200},
		{"書き: SA token では書けない", write, map[string]string{"Authorization": "Bearer " + signSA(t, key, claims{})}, 401},
		{"書き: 長さの違うトークン", write, map[string]string{"api-key": "sk-write-longer"}, 401},
	}
	for _, c := range cases {
		if got := call(c.h, c.headers); got != c.want {
			t.Errorf("%s: %d(期待 %d)", c.name, got, c.want)
		}
	}
	// 静的トークンを設定していなければ、空でも sk- でも通さない
	empty := (&Server{}).requireWriteAuth(ok)
	if got := call(empty, map[string]string{"api-key": "sk-"}); got != 401 {
		t.Errorf("WRITE_TOKEN が空なのに %d", got)
	}
}
