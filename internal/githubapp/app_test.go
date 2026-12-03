package githubapp_test

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"strings"
	"testing"
	"time"

	"github.com/sifatulrabbi/myrunner/internal/githubapp"
)

var testKey = func() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
}()

func TestAppJWTIsSignedAndShortLived(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	jwt, err := githubapp.App{ID: "123", PrivateKey: testKey}.JWT(now)
	if err != nil {
		t.Fatal(err)
	}
	claims := verifyJWT(t, jwt)
	if claims["iss"] != "123" {
		t.Errorf("iss %v", claims["iss"])
	}
	iat, exp := int64(claims["iat"].(float64)), int64(claims["exp"].(float64))
	if iat > now.Unix() || iat < now.Add(-time.Minute).Unix() {
		t.Errorf("iat %v should be backdated up to a minute for clock drift", time.Unix(iat, 0))
	}
	if exp <= now.Unix() || exp > now.Add(10*time.Minute).Unix() {
		t.Errorf("exp %v must be within GitHub's 10 minute maximum", time.Unix(exp, 0))
	}
}

func TestParsePrivateKeyFromKeychainValue(t *testing.T) {
	for name, block := range map[string]*pem.Block{
		"PKCS#1 as GitHub issues it": {Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(testKey)},
		"PKCS#8":                     {Type: "PRIVATE KEY", Bytes: must(x509.MarshalPKCS8PrivateKey(testKey))},
	} {
		t.Run(name, func(t *testing.T) {
			value := base64.StdEncoding.EncodeToString(pem.EncodeToMemory(block)) + "\n"

			key, err := githubapp.ParsePrivateKey([]byte(value))
			if err != nil {
				t.Fatal(err)
			}
			if !key.Equal(testKey) {
				t.Fatal("parsed a different key")
			}
		})
	}
}

func TestParsePrivateKeyRejectsARawPEM(t *testing.T) {
	_, err := githubapp.ParsePrivateKey(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(testKey)}))
	if err == nil || !strings.Contains(err.Error(), "base64") {
		t.Fatalf("err %v", err)
	}
}

func verifyJWT(t *testing.T, jwt string) map[string]any {
	t.Helper()
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %q", jwt)
	}
	var header map[string]any
	decodeSegment(t, parts[0], &header)
	if header["alg"] != "RS256" {
		t.Fatalf("alg %v", header["alg"])
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&testKey.PublicKey, crypto.SHA256, digest[:], sig); err != nil {
		t.Fatalf("signature: %v", err)
	}
	var claims map[string]any
	decodeSegment(t, parts[1], &claims)
	return claims
}

func decodeSegment(t *testing.T, seg string, v any) {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatal(err)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
