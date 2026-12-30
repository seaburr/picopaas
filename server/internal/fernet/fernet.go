// Package fernet reads and writes the encrypted database columns: Fernet tokens as Python's cryptography makes them,
// with older keys tried for decryption only (MultiFernet). Port of app/crypto.py.
package fernet

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"time"
)

// ErrInvalid is returned for any token no key can read. It never says why.
var ErrInvalid = errors.New("could not decrypt value")

type key struct{ sign, enc []byte }

// Box encrypts with the current key and decrypts with any of its keys.
type Box struct{ keys []key }

// New builds a Box. current and previous are url-safe base64 of 32 bytes (Fernet.generate_key()).
func New(current string, previous ...string) (*Box, error) {
	b := &Box{}
	for i, s := range append([]string{current}, previous...) {
		if i > 0 && s == current {
			continue
		}
		raw, err := base64.URLEncoding.DecodeString(s)
		if err != nil || len(raw) != 32 {
			return nil, errors.New("a Fernet key must be 32 url-safe base64-encoded bytes")
		}
		b.keys = append(b.keys, key{raw[:16], raw[16:]})
	}
	return b, nil
}

const header = 1 + 8 + aes.BlockSize // version, timestamp, IV

// Encrypt returns a new token under the current key.
func (b *Box) Encrypt(plain string) (string, error) {
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	out := make([]byte, header+len(plain)+pad, header+len(plain)+pad+sha256.Size)
	out[0] = 0x80
	binary.BigEndian.PutUint64(out[1:9], uint64(time.Now().Unix()))
	if _, err := rand.Read(out[9:header]); err != nil {
		return "", err
	}
	copy(out[header:], plain)
	for i := header + len(plain); i < len(out); i++ {
		out[i] = byte(pad)
	}
	block, err := aes.NewCipher(b.keys[0].enc)
	if err != nil {
		return "", err
	}
	cipher.NewCBCEncrypter(block, out[9:header]).CryptBlocks(out[header:], out[header:])
	return base64.URLEncoding.EncodeToString(append(out, mac(b.keys[0], out)...)), nil
}

func mac(k key, msg []byte) []byte {
	m := hmac.New(sha256.New, k.sign)
	m.Write(msg)
	return m.Sum(nil)
}

// Decrypt reads a token made with any of the keys. Tokens do not expire.
func (b *Box) Decrypt(token string) (string, error) {
	plain, _, err := b.open(token)
	return plain, err
}

// NeedsRotation reports whether token is readable, but only with a previous key.
func (b *Box) NeedsRotation(token string) (bool, error) {
	_, i, err := b.open(token)
	return i > 0, err
}

func (b *Box) open(token string) (string, int, error) {
	raw, err := base64.URLEncoding.DecodeString(token)
	if err != nil || len(raw) < header+aes.BlockSize+sha256.Size || raw[0] != 0x80 {
		return "", 0, ErrInvalid
	}
	msg, sum := raw[:len(raw)-sha256.Size], raw[len(raw)-sha256.Size:]
	body := msg[header:]
	if len(body)%aes.BlockSize != 0 {
		return "", 0, ErrInvalid
	}
	for i, k := range b.keys {
		if !hmac.Equal(sum, mac(k, msg)) {
			continue
		}
		block, err := aes.NewCipher(k.enc)
		if err != nil {
			return "", 0, ErrInvalid
		}
		plain := make([]byte, len(body))
		cipher.NewCBCDecrypter(block, msg[9:header]).CryptBlocks(plain, body)
		n := int(plain[len(plain)-1])
		if n < 1 || n > aes.BlockSize {
			return "", 0, ErrInvalid
		}
		for _, c := range plain[len(plain)-n:] {
			if int(c) != n {
				return "", 0, ErrInvalid
			}
		}
		return string(plain[:len(plain)-n]), i, nil
	}
	return "", 0, ErrInvalid
}
