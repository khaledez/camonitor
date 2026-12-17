// Decoding of the PKCS#12 client certificate Centurion issues at login.
//
// Since December 2026 the gateway encodes it in BER (indefinite lengths,
// chunked octet strings), while Go's asn1 and pkcs12 packages read only the
// strict DER subset. pfxToDER rewrites the file so they can.
package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"hash"
	"strings"
	"unicode/utf16"

	pkcs12 "software.sslmate.com/src/go-pkcs12"
)

// centsysPFXToPEM decodes the GetCertificate response (a JSON object with a
// base64 PKCS#12 blob and its password) into PEM cert and key.
func centsysPFXToPEM(body []byte) (certPEM, keyPEM []byte, err error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, nil, fmt.Errorf("centsys: GetCertificate body: %w", err)
	}
	pick := func(names ...string) string {
		for k, v := range raw {
			for _, n := range names {
				if strings.EqualFold(k, n) {
					var s string
					_ = json.Unmarshal(v, &s)
					return s
				}
			}
		}
		return ""
	}
	pfxB64 := pick("certificatePfxBase64", "pfxBase64")
	password := pick("certificatePassword", "password")
	if pfxB64 == "" {
		return nil, nil, errors.New("centsys: GetCertificate returned no certificate")
	}
	pfx, err := base64.StdEncoding.DecodeString(pfxB64)
	if err != nil {
		return nil, nil, fmt.Errorf("centsys: certificate base64: %w", err)
	}
	pfx, err = pfxToDER(pfx, password)
	if err != nil {
		return nil, nil, fmt.Errorf("centsys: certificate to DER: %w", err)
	}
	// DecodeChain, unlike Decode, tolerates a bundled CA certificate.
	key, cert, _, err := pkcs12.DecodeChain(pfx, password)
	if err != nil {
		return nil, nil, fmt.Errorf("centsys: certificate decode: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, fmt.Errorf("centsys: marshal key: %w", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, nil
}

// The outer layers of a PKCS#12 file (RFC 7292). Contents holds the keys and
// certificates as another encoded document, and Mac authenticates its bytes.
type pfxFile struct {
	Version  int
	AuthSafe struct {
		ContentType asn1.ObjectIdentifier
		Contents    []byte `asn1:"explicit,tag:0"`
	}
	Mac pfxMAC
}

type pfxMAC struct {
	Digest struct {
		Algorithm pkix.AlgorithmIdentifier
		Value     []byte
	}
	Salt       []byte
	Iterations int `asn1:"optional,default:1"`
}

// pfxToDER re-encodes a BER PKCS#12 file as DER; a DER file is returned as is.
//
// The contents are BER too, and converting them changes the bytes the MAC
// covers. So we check the original MAC ourselves, then issue a new one.
func pfxToDER(pfx []byte, password string) ([]byte, error) {
	der, err := berToDER(pfx)
	if err != nil {
		return nil, err
	}
	if bytes.Equal(der, pfx) {
		return pfx, nil
	}

	var file pfxFile
	if _, err := asn1.Unmarshal(der, &file); err != nil {
		return nil, err
	}
	originalMAC, err := file.Mac.compute(file.AuthSafe.Contents, password)
	if err != nil {
		return nil, err
	}
	if !hmac.Equal(originalMAC, file.Mac.Digest.Value) {
		return nil, errors.New("wrong password or corrupted file")
	}

	file.AuthSafe.Contents, err = berToDER(file.AuthSafe.Contents)
	if err != nil {
		return nil, err
	}
	file.Mac.Digest.Value, err = file.Mac.compute(file.AuthSafe.Contents, password)
	if err != nil {
		return nil, err
	}
	return asn1.Marshal(file)
}

var (
	oidSHA1   = asn1.ObjectIdentifier{1, 3, 14, 3, 2, 26}
	oidSHA256 = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 1}
)

// compute returns the HMAC of contents, with the key derived from the
// password as RFC 7292 appendix B.2 prescribes. The MAC key is exactly one
// hash long, so a single round of that derivation is enough.
func (m pfxMAC) compute(contents []byte, password string) ([]byte, error) {
	var newHash func() hash.Hash
	switch algorithm := m.Digest.Algorithm.Algorithm; {
	case algorithm.Equal(oidSHA1):
		newHash = sha1.New
	case algorithm.Equal(oidSHA256):
		newHash = sha256.New
	default:
		return nil, fmt.Errorf("unsupported MAC algorithm %s", algorithm)
	}

	const macKeyPurpose = 3 // the RFC's "ID" byte for integrity keys
	blockSize := newHash().BlockSize()
	seed := bytes.Repeat([]byte{macKeyPurpose}, blockSize)
	seed = append(seed, repeatToBlocks(m.Salt, blockSize)...)
	seed = append(seed, repeatToBlocks(utf16Password(password), blockSize)...)

	key := seed
	for range m.Iterations {
		h := newHash()
		h.Write(key)
		key = h.Sum(nil)
	}

	mac := hmac.New(newHash, key)
	mac.Write(contents)
	return mac.Sum(nil), nil
}

// utf16Password is the big-endian, zero-terminated form PKCS#12 hashes.
func utf16Password(password string) []byte {
	var out []byte
	for _, unit := range utf16.Encode([]rune(password)) {
		out = binary.BigEndian.AppendUint16(out, unit)
	}
	return append(out, 0, 0)
}

// repeatToBlocks repeats data until it fills a whole number of blocks.
func repeatToBlocks(data []byte, blockSize int) []byte {
	blocks := (len(data) + blockSize - 1) / blockSize
	size := blocks * blockSize
	var out []byte
	for len(out) < size {
		out = append(out, data...)
	}
	return out[:size]
}

// berToDER re-encodes one BER value as DER.
func berToDER(ber []byte) ([]byte, error) {
	value, rest, err := readBER(ber)
	if err != nil {
		return nil, err
	}
	if len(rest) != 0 {
		return nil, errors.New("ber: trailing data")
	}
	return asn1.Marshal(value)
}

var (
	errBERTruncated = errors.New("ber: truncated data")
	berEndMarker    = []byte{0, 0} // closes a value of indefinite length
)

// readBER reads the first value in data, with everything inside it already
// converted to DER, and returns the bytes that follow it.
func readBER(data []byte) (value asn1.RawValue, rest []byte, err error) {
	if len(data) < 2 {
		return value, nil, errBERTruncated
	}
	tag, lengthByte, body := data[0], data[1], data[2:]
	value.Class = int(tag >> 6)
	value.IsCompound = tag&0x20 != 0
	value.Tag = int(tag & 0x1f)
	if value.Tag == 0x1f {
		return value, nil, errors.New("ber: multi-byte tags are not supported")
	}

	isIndefinite := lengthByte == 0x80
	if !isIndefinite {
		body, rest, err = cutBody(lengthByte, body)
		if err != nil {
			return value, nil, err
		}
	}
	if !value.IsCompound {
		if isIndefinite {
			return value, nil, errors.New("ber: indefinite length on a primitive value")
		}
		value.Bytes = body
		return value, rest, nil
	}

	var children []asn1.RawValue
	for {
		if isIndefinite && bytes.HasPrefix(body, berEndMarker) {
			rest = body[len(berEndMarker):]
			break
		}
		if !isIndefinite && len(body) == 0 {
			break
		}
		var child asn1.RawValue
		child, body, err = readBER(body)
		if err != nil {
			return value, nil, err
		}
		children = append(children, child)
	}

	if isEncryptedContentInfo(children) {
		children[2], err = joinChunks(children[2])
		if err != nil {
			return value, nil, err
		}
	}
	for _, child := range children {
		der, err := asn1.Marshal(child)
		if err != nil {
			return value, nil, err
		}
		value.Bytes = append(value.Bytes, der...)
	}

	isChunkedString := value.Class == asn1.ClassUniversal && value.Tag == asn1.TagOctetString
	if isChunkedString {
		value, err = joinChunks(value)
	}
	return value, rest, err
}

// isEncryptedContentInfo recognises {type OID, algorithm SEQUENCE, [0] data}.
// Its [0] is itself a chunked octet string, only relabelled, whereas any other
// [0] in the file is a wrapper that must be kept. The tag can't tell them apart.
func isEncryptedContentInfo(children []asn1.RawValue) bool {
	if len(children) != 3 {
		return false
	}
	contentType, algorithm, data := children[0], children[1], children[2]
	isChunkedData := data.Class == asn1.ClassContextSpecific && data.Tag == 0 && data.IsCompound
	return contentType.Tag == asn1.TagOID && algorithm.Tag == asn1.TagSequence && isChunkedData
}

// joinChunks turns an octet string split into chunks back into a plain one.
func joinChunks(chunked asn1.RawValue) (asn1.RawValue, error) {
	joined := asn1.RawValue{Class: chunked.Class, Tag: chunked.Tag}
	for remaining := chunked.Bytes; len(remaining) > 0; {
		var chunk []byte
		var err error
		remaining, err = asn1.Unmarshal(remaining, &chunk)
		if err != nil {
			return joined, fmt.Errorf("ber: octet string chunk: %w", err)
		}
		joined.Bytes = append(joined.Bytes, chunk...)
	}
	return joined, nil
}

// cutBody splits data after the body whose definite length starts with
// lengthByte: the length itself, or how many of the next bytes encode it.
func cutBody(lengthByte byte, data []byte) (body, rest []byte, err error) {
	length := int(lengthByte)
	if lengthByte > 0x80 {
		lengthSize := int(lengthByte & 0x7f)
		if lengthSize > 4 {
			return nil, nil, errors.New("ber: length too large")
		}
		if lengthSize > len(data) {
			return nil, nil, errBERTruncated
		}
		length = 0
		for _, b := range data[:lengthSize] {
			length = length<<8 | int(b)
		}
		data = data[lengthSize:]
	}
	if length > len(data) {
		return nil, nil, errBERTruncated
	}
	return data[:length], data[length:], nil
}
