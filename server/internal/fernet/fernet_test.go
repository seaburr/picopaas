package fernet

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"strings"
	"testing"
)

func fkey(c string) string { return base64.URLEncoding.EncodeToString([]byte(strings.Repeat(c, 32))) }

func TestKeys(t *testing.T) {
	for _, bad := range []string{"", "short", "!!", base64.URLEncoding.EncodeToString(make([]byte, 31))} {
		if _, err := New(bad); err == nil {
			t.Errorf("key %q accepted", bad)
		}
		if _, err := New(fkey("a"), bad); err == nil {
			t.Errorf("previous key %q accepted", bad)
		}
	}
	old, _ := New(fkey("a"))
	token, err := old.Encrypt("hello")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := New(fkey("b"), fkey("b"), fkey("a")) // the current key repeated as a previous one counts once
	if len(b.keys) != 2 {
		t.Errorf("%d keys", len(b.keys))
	}
	if s, err := b.Decrypt(token); s != "hello" || err != nil {
		t.Errorf("%q, %v", s, err)
	}
	if rot, err := b.NeedsRotation(token); !rot || err != nil {
		t.Error("an old token needs no rotation?", err)
	}
	if _, err := old.Decrypt(mustEncrypt(t, b, "x")); err != ErrInvalid {
		t.Error("an unknown key decrypts")
	}
}

func mustEncrypt(t *testing.T, b *Box, s string) string {
	t.Helper()
	token, err := b.Encrypt(s)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// Every damaged token is refused with the same error, whatever is wrong with it.
func TestDamage(t *testing.T) {
	b, _ := New(fkey("a"))
	raw, _ := base64.URLEncoding.DecodeString(mustEncrypt(t, b, "hello"))
	try := func(name string, raw []byte) {
		t.Helper()
		if s, err := b.Decrypt(base64.URLEncoding.EncodeToString(raw)); err != ErrInvalid || s != "" {
			t.Errorf("%s: %q, %v", name, s, err)
		}
	}
	for i := range raw {
		bad := append([]byte(nil), raw...)
		bad[i] ^= 1
		try("a flipped bit", bad)
	}
	for i := range raw {
		try("a cut token", raw[:i])
	}
	if _, err := b.Decrypt("not base64!"); err != ErrInvalid {
		t.Error(err)
	}
	// Correctly signed, but wrong inside: only someone with the key can make these.
	sign := func(plain []byte) []byte {
		out := append([]byte(nil), raw[:header]...)
		if len(plain)%aes.BlockSize == 0 {
			block, _ := aes.NewCipher(b.keys[0].enc)
			enc := make([]byte, len(plain))
			cipher.NewCBCEncrypter(block, out[9:header]).CryptBlocks(enc, plain)
			plain = enc
		}
		out = append(out, plain...)
		return append(out, mac(b.keys[0], out)...)
	}
	try("half a block", sign(make([]byte, 24)))
	try("padding 0", sign(make([]byte, 16)))
	try("padding 17", sign([]byte(strings.Repeat("\x11", 16))))
	try("uneven padding", sign([]byte(strings.Repeat("\x01", 14)+"\x03\x03")))
}
