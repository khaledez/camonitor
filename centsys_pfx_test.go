package main

import (
	"bytes"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"os"
	"testing"

	pkcs12 "software.sslmate.com/src/go-pkcs12"
)

const testPFXPassword = "test-password"

func getCertificateBody(t *testing.T, pfx []byte, password string) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]string{
		"certificatePfxBase64": base64.StdEncoding.EncodeToString(pfx),
		"certificatePassword":  password,
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func readTestdata(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func assertClientCert(t *testing.T, body []byte) {
	t.Helper()
	certPEM, keyPEM, err := centsysPFXToPEM(body)
	if err != nil {
		t.Fatalf("centsysPFXToPEM: %v", err)
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("cert and key don't pair: %v", err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if leaf.Subject.CommonName != "test-client" {
		t.Errorf("CN = %q, want test-client", leaf.Subject.CommonName)
	}
}

// Since December 2026 Centurion issues the certificate in BER. The fixtures
// hold a throwaway key written by BouncyCastle, which uses the same encoding:
// indefinite lengths and octet strings split into 1000-byte chunks.
func TestCentsysPFXToPEMReadsBER(t *testing.T) {
	for _, fixture := range []string{"centsys_ber.p12", "centsys_ber_chain.p12"} {
		t.Run(fixture, func(t *testing.T) {
			assertClientCert(t, getCertificateBody(t, readTestdata(t, fixture), testPFXPassword))
		})
	}
}

func TestCentsysPFXToPEMReadsDER(t *testing.T) {
	// Borrow the fixture's key and re-encode it the strict way.
	certPEM, keyPEM, err := centsysPFXToPEM(getCertificateBody(t, readTestdata(t, "centsys_ber.p12"), testPFXPassword))
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	der, err := pkcs12.Modern.WithRand(rand.Reader).Encode(pair.PrivateKey, pair.Leaf, nil, testPFXPassword)
	if err != nil {
		t.Fatal(err)
	}
	assertClientCert(t, getCertificateBody(t, der, testPFXPassword))

	// This file has a SHA-256 MAC where the BER fixtures have SHA-1, so check
	// our MAC agrees with the library's for that hash as well.
	var file pfxFile
	if _, err := asn1.Unmarshal(der, &file); err != nil {
		t.Fatal(err)
	}
	mac, err := file.Mac.compute(file.AuthSafe.Contents, testPFXPassword)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mac, file.Mac.Digest.Value) {
		t.Error("SHA-256 MAC differs from the library's")
	}
}

func TestCentsysPFXToPEMRejectsBadInput(t *testing.T) {
	ber := readTestdata(t, "centsys_ber.p12")

	// Flip a byte inside the first chunk: the structure stays valid, the MAC doesn't.
	tampered := append([]byte(nil), ber...)
	tampered[900] ^= 0xff

	cases := map[string][]byte{
		"wrong password": getCertificateBody(t, ber, "nope"),
		"tampered":       getCertificateBody(t, tampered, testPFXPassword),
		"truncated":      getCertificateBody(t, ber[:len(ber)/2], testPFXPassword),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if _, _, err := centsysPFXToPEM(body); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}
