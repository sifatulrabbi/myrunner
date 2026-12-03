package githubapp

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"os/exec"
)

func PrivateKeyFromKeychain(ctx context.Context, service, account string) (*rsa.PrivateKey, error) {
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "security", "find-generic-password", "-s", service, "-a", account, "-w")
	cmd.Stderr = &stderr
	value, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("read Keychain item service=%q account=%q: %w: %s", service, account, err, bytes.TrimSpace(stderr.Bytes()))
	}
	return ParsePrivateKey(value)
}

func ParsePrivateKey(keychainValue []byte) (*rsa.PrivateKey, error) {
	pemBytes, err := base64.StdEncoding.DecodeString(string(bytes.TrimSpace(keychainValue)))
	if err != nil {
		return nil, fmt.Errorf("Keychain value must be the PEM file base64-encoded on one line: %w", err)
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("Keychain value does not decode to a PEM private key")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse private key: %w", err)
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("private key is not RSA")
	}
	return key, nil
}
