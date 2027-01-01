package store

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"github.com/seaburr/picopaas/server/internal/config"
)

func open(url string) (*DB, error) {
	return Open(context.Background(), &config.Config{DatabaseURL: url})
}

func TestOpenRefusals(t *testing.T) {
	dir := t.TempDir()
	empty, notCA := filepath.Join(dir, "empty.db"), filepath.Join(dir, "ca.pem")
	for _, p := range []string{empty, notCA} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, url := range map[string]string{
		"missing file": "sqlite:///" + dir + "/nope.db", "no schema": "sqlite:///" + empty, "other database": "oracle://u:hunter-two@h/d", "bad PostgreSQL URL": "postgresql://u:hunter-two@127.0.0.1:1/d?sslmode=nonsense",
		"PostgreSQL, nobody listening": "postgresql+psycopg://u:hunter-two@127.0.0.1:1/d", "PostgreSQL, no CA file": "postgresql://u:hunter-two@127.0.0.1:1/d?ssl_ca=" + dir + "/nope",
		"not a URL": "://hunter-two", "no CA file": "mysql+pymysql://u:hunter-two@127.0.0.1:1/d?ssl_ca=" + dir + "/nope",
		"empty CA file": "mysql+pymysql://u:hunter-two@127.0.0.1:1/d?ssl_ca=" + notCA, "nobody listening": "mysql+pymysql://u:hunter-two@127.0.0.1:1/d",
	} {
		_, err := open(url)
		if err == nil {
			t.Errorf("%s: opened", name)
		} else if strings.Contains(err.Error(), "hunter-two") {
			t.Errorf("%s: the error shows the password: %v", name, err)
		}
	}
}

func TestTime(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 678901234, time.FixedZone("x", 3600))
	v, err := At(at).Value()
	if err != nil || v != "2026-01-02 02:04:05.678901" {
		t.Errorf("%v, %v", v, err)
	}
	for _, src := range []any{at, "2026-01-02 02:04:05.678901", []byte("2026-01-02 02:04:05.678901")} {
		var got Time
		if err := got.Scan(src); err != nil || got.JSON() != "2026-01-02T02:04:05.678901" {
			t.Errorf("%T: %v, %v", src, got.JSON(), err)
		}
	}
	var got Time
	if err := got.Scan("2026-01-02 03:04:05"); err != nil || got.JSON() != "2026-01-02T03:04:05" {
		t.Errorf("whole seconds: %v, %v", got.JSON(), err)
	}
	if err := got.Scan(nil); err != nil || got.JSON() != nil {
		t.Error("NULL")
	}
	if v, err := got.Value(); v != nil || err != nil {
		t.Error("NULL value")
	}
	if got.Scan(5) == nil || got.Scan("yesterday") == nil {
		t.Error("accepted a bad time")
	}
}

func TestIsIntegrity(t *testing.T) {
	for n, want := range map[uint16]bool{1062: true, 1452: true, 1213: false, 1045: false} {
		if IsIntegrity(&mysql.MySQLError{Number: n}) != want {
			t.Errorf("%d", n)
		}
	}
	if IsIntegrity(nil) || IsIntegrity(errors.New("x")) {
		t.Error("not an integrity error")
	}
}

func TestCut(t *testing.T) {
	if Cut("añb", 2) != "añ" || Cut("ab", 5) != "ab" || Cut("ab", 0) != "" {
		t.Error("Cut")
	}
}

func TestTranslate(t *testing.T) {
	for in, want := range map[string]string{
		"SELECT 1":                               "SELECT 1",
		"SELECT `key` FROM t WHERE a = ? OR b=?": `SELECT "key" FROM t WHERE a = $1 OR b=$2`,
		"SELECT 'it''s ? `x`' , ?":               "SELECT 'it''s ? `x`' , $1",
		"SELECT '☃?', ?":                         "SELECT '☃?', $1",
	} {
		if got := translate(in); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}

// With ?ssl_ca= the server's certificate is always checked, and there's no way back to a connection without TLS.
func TestTLS(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(1), IsCA: true, BasicConstraintsValid: true,
		NotAfter: time.Now().Add(time.Hour)}, &x509.Certificate{SerialNumber: big.NewInt(1)}, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	// This server only says "no TLS here", as an attacker in the middle would.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var plain atomic.Int32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			b := make([]byte, 8)
			_, _ = io.ReadFull(c, b)
			if binary.BigEndian.Uint32(b[4:]) != 80877103 { // not an SSLRequest: it started talking without TLS
				plain.Add(1)
			}
			_, _ = c.Write([]byte("N"))
			c.Close()
		}
	}()
	for _, more := range []string{"", "&sslmode=disable", "&sslmode=prefer"} {
		if _, err := open("postgresql://u:hunter-two@" + l.Addr().String() + "/d?ssl_ca=" + ca + more); err == nil {
			t.Error("connected")
		}
	}
	if plain.Load() != 0 {
		t.Error("it fell back to a connection without TLS")
	}
	if _, err := open("mysql://u:hunter-two@localhost/d?ssl_ca=" + ca); err == nil {
		t.Error("connected")
	}
}

// A column that this list misses can't be read any more once the platform's old key is gone.
func TestEverySecretIsReencrypted(t *testing.T) {
	files, err := filepath.Glob("migrations/sqlite/*.sql")
	if err != nil || len(files) < 2 {
		t.Fatal(files, err)
	}
	var schema []byte
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		schema = append(schema, raw...)
	}
	listed := map[string]bool{}
	for _, s := range secrets {
		f := strings.Fields(string(s[0]))
		listed[f[4]+"."+f[2]] = true
	}
	table, found := "", 0
	for line := range strings.Lines(string(schema)) {
		f := strings.Fields(line)
		if len(f) > 2 && f[0] == "CREATE" && f[1] == "TABLE" {
			table = f[2]
		} else if len(f) > 1 && (strings.HasSuffix(f[0], "_enc") || strings.HasSuffix(f[0], "_encrypted")) {
			if found++; !listed[table+"."+f[0]] {
				t.Error("missing:", table+"."+f[0])
			}
		}
	}
	if found != len(secrets) {
		t.Errorf("the schema has %d encrypted columns, the list %d", found, len(secrets))
	}
}
