// Package push delivers notifications to the Android app through FCM and
// UnifiedPush. Every payload is end-to-end encrypted with Web Push message
// encryption (RFC 8291), so Google and push distributors only see an
// opaque blob.
package push

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
)

const (
	// recordSize is the RFC 8188 record size advertised in the header; the
	// whole payload is one record.
	recordSize = 4096
	headerLen  = 16 + 4 + 1 + 65
	// MaxPlaintext is the largest payload that fits one 4096-byte record.
	MaxPlaintext = recordSize - 16 - 1
)

var ErrInvalidKeys = errors.New("invalid push encryption keys")

// Encrypt encrypts plaintext for a receiver's P-256 public key (65 bytes,
// uncompressed) and 16-byte auth secret, producing an aes128gcm body.
func Encrypt(plaintext, receiverPub, authSecret []byte) ([]byte, error) {
	sender, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	return encrypt(plaintext, receiverPub, authSecret, sender, salt)
}

func encrypt(plaintext, receiverPub, authSecret []byte, sender *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	if len(authSecret) != 16 {
		return nil, ErrInvalidKeys
	}
	if len(plaintext) > MaxPlaintext {
		return nil, errors.New("push payload too large")
	}
	uaPub, err := ecdh.P256().NewPublicKey(receiverPub)
	if err != nil {
		return nil, ErrInvalidKeys
	}
	secret, err := sender.ECDH(uaPub)
	if err != nil {
		return nil, err
	}
	asPub := sender.PublicKey().Bytes()

	// RFC 8291 §3.4: combine the ECDH secret with the auth secret.
	prkKey, err := hkdf.Extract(sha256.New, secret, authSecret)
	if err != nil {
		return nil, err
	}
	keyInfo := "WebPush: info\x00" + string(receiverPub) + string(asPub)
	ikm, err := hkdf.Expand(sha256.New, prkKey, keyInfo, 32)
	if err != nil {
		return nil, err
	}
	// RFC 8188 §2.2-2.3: content encryption key and nonce.
	prk, err := hkdf.Extract(sha256.New, ikm, salt)
	if err != nil {
		return nil, err
	}
	cek, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	out := make([]byte, headerLen, headerLen+len(plaintext)+1+gcm.Overhead())
	copy(out, salt)
	binary.BigEndian.PutUint32(out[16:], recordSize)
	out[20] = byte(len(asPub))
	copy(out[21:], asPub)
	// A single, final record: content followed by the 0x02 delimiter.
	record := append(append(make([]byte, 0, len(plaintext)+1), plaintext...), 0x02)
	return gcm.Seal(out, nonce, record, nil), nil
}

// Decrypt reverses Encrypt for a receiver's private key. The server never
// needs it; tests and tools do.
func Decrypt(body []byte, receiver *ecdh.PrivateKey, authSecret []byte) ([]byte, error) {
	if len(body) < headerLen+17 || body[20] != 65 {
		return nil, errors.New("malformed push body")
	}
	salt, asPubBytes, ct := body[:16], body[21:headerLen], body[headerLen:]
	asPub, err := ecdh.P256().NewPublicKey(asPubBytes)
	if err != nil {
		return nil, err
	}
	secret, err := receiver.ECDH(asPub)
	if err != nil {
		return nil, err
	}
	prkKey, _ := hkdf.Extract(sha256.New, secret, authSecret)
	ikm, _ := hkdf.Expand(sha256.New, prkKey, "WebPush: info\x00"+string(receiver.PublicKey().Bytes())+string(asPubBytes), 32)
	prk, _ := hkdf.Extract(sha256.New, ikm, salt)
	cek, _ := hkdf.Expand(sha256.New, prk, "Content-Encoding: aes128gcm\x00", 16)
	nonce, _ := hkdf.Expand(sha256.New, prk, "Content-Encoding: nonce\x00", 12)
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return nil, err
	}
	// Strip padding: trailing zeros, then the delimiter.
	i := len(plain) - 1
	for i >= 0 && plain[i] == 0 {
		i--
	}
	if i < 0 || plain[i] != 0x02 {
		return nil, errors.New("bad push padding")
	}
	return plain[:i], nil
}
