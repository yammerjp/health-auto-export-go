package main

// Kubernetes の projected ServiceAccount token を検証し、許可表に照らした呼び出し元の名前を返す。
//
//   - 鍵は API サーバーの JWKS(https://kubernetes.default.svc/openid/v1/jwks)から、自分の SA token を付けて取る。
//     discovery の jwks_uri はノードの IP を指していることがあり、そのノードが落ちると読めないので使わない。
//     JWKS を読めるのは group system:serviceaccounts だけ(匿名は不可)。
//   - 確かめるのは iss・aud・exp・sub。aud を確かめないと別の受け手向けの token を使い回せるので、audience は必須。
//   - 鍵はキャッシュし、知らない kid のときだけ取り直す(取れなくても、知っている鍵の token は通り続ける)。

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
)

const (
	k8sIssuer  = "https://kubernetes.default.svc.cluster.local"
	k8sJWKSURL = "https://kubernetes.default.svc/openid/v1/jwks"
	k8sSADir   = "/var/run/secrets/kubernetes.io/serviceaccount"
)

var (
	jwtFormat = regexp.MustCompile(`^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$`)
	subFormat = regexp.MustCompile(`^system:serviceaccount:[a-z0-9-]+:[a-z0-9-]+$`)
)

// SATokenVerifier は audience を 1 つに決めた検証器。
type SATokenVerifier struct {
	verifier *oidc.IDTokenVerifier
	callers  map[string]string
}

// NewSATokenVerifier: audience は必須。callers は sub → 呼び出し元の名前。
func NewSATokenVerifier(audience string, callers map[string]string, keys oidc.KeySet) (*SATokenVerifier, error) {
	if audience == "" {
		return nil, errors.New("audience は必須")
	}
	v := oidc.NewVerifier(k8sIssuer, keys, &oidc.Config{
		ClientID:             audience,
		SupportedSigningAlgs: []string{oidc.RS256, oidc.ES256},
	})
	return &SATokenVerifier{verifier: v, callers: callers}, nil
}

// Verify は正しければ呼び出し元の名前と sub を返す。
func (s *SATokenVerifier) Verify(ctx context.Context, token string) (name, sub string, err error) {
	if !jwtFormat.MatchString(token) {
		return "", "", errors.New("JWT ではない")
	}
	t, err := s.verifier.Verify(ctx, token)
	if err != nil {
		return "", "", err
	}
	name, ok := s.callers[t.Subject]
	if !ok {
		return "", t.Subject, fmt.Errorf("sub が許可表に無い: %s", t.Subject)
	}
	return name, t.Subject, nil
}

// ParseSACallers は "system:serviceaccount:<ns>:<sa>=名前,..." を読む。SA default は書けない(何でも動く Pod が使う)。
func ParseSACallers(spec string) (map[string]string, error) {
	out := map[string]string{}
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		i := strings.LastIndex(part, "=")
		if i < 1 || i == len(part)-1 || !subFormat.MatchString(part[:i]) {
			return nil, fmt.Errorf(`"system:serviceaccount:<ns>:<sa>=<名前>" の形ではない: %s`, part)
		}
		if strings.HasSuffix(part[:i], ":default") {
			return nil, fmt.Errorf("SA default は許可表に書けない: %s", part[:i])
		}
		out[part[:i]] = part[i+1:]
	}
	return out, nil
}

// KubeKeySet は API サーバーの JWKS を、Pod の SA token と CA で取る鍵の集まり。
// token は kubelet が入れ替えるので、取るたびにファイルから読む。
func KubeKeySet() (oidc.KeySet, error) {
	ca, err := os.ReadFile(k8sSADir + "/ca.crt")
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("ca.crt を読めない")
	}
	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &saTokenTransport{
			tokenPath: k8sSADir + "/token",
			base:      &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
		},
	}
	return oidc.NewRemoteKeySet(oidc.ClientContext(context.Background(), client), k8sJWKSURL), nil
}

type saTokenTransport struct {
	tokenPath string
	base      http.RoundTripper
}

func (t *saTokenTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	token, err := os.ReadFile(t.tokenPath)
	if err != nil {
		return nil, err
	}
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	// application/json だけを受けると言うと 406 になる(返すのは application/jwk-set+json)
	req.Header.Set("Accept", "application/jwk-set+json")
	return t.base.RoundTrip(req)
}
