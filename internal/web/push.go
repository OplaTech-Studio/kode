package web

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"path/filepath"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
)

// Subscription is where the push service of a browser takes messages for a device, and the
// keys for them. The service cannot read what it passes on.
type Subscription struct {
	Endpoint string `json:"endpoint"`
	Key      string `json:"key"`    // the public key of the browser, "p256dh"
	Secret   string `json:"secret"` // that it shares with kode, "auth"
}

const (
	maxEndpoint = 2000
	pushTime    = 10 * time.Second
	pushAnswer  = 4 << 10
	// pushContact tells a push service who is behind the messages. It is the same for every
	// kode, so that it says nothing about the user.
	pushContact = "https://github.com/OplaTech-Studio/kode"
)

var b64 = base64.RawURLEncoding

// check refuses a subscription that no browser would give. The address is one that kode goes
// to by itself later, so it has to be a public one with HTTPS.
func (s Subscription) check() error {
	if len(s.Endpoint) > maxEndpoint {
		return errors.New("the address of the push service is too long")
	}
	u, err := httpclient.ParseWebTargetURL(s.Endpoint, false, false)
	if err != nil {
		return err
	}
	if u.Scheme != "https" || u.User != nil {
		return errors.New("a push service has an https address")
	}
	_, _, err = s.keys()
	return err
}

func (s Subscription) keys() (*ecdh.PublicKey, []byte, error) {
	point, err := b64.DecodeString(s.Key)
	if err != nil {
		return nil, nil, err
	}
	key, err := ecdh.P256().NewPublicKey(point)
	if err != nil {
		return nil, nil, err
	}
	secret, err := b64.DecodeString(s.Secret)
	if err == nil && len(secret) != 16 {
		err = errors.New("the secret of a push subscription has 16 bytes")
	}
	return key, secret, err
}

// maxPushText is what fits into the one record that a push message has.
const maxPushText = 3500

// seal encrypts text for the browser of s, as RFC 8291 has it: with a key that is made for
// this message alone.
func (s Subscription) seal(text []byte, own *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	theirs, secret, err := s.keys()
	if err != nil {
		return nil, err
	}
	if len(text) > maxPushText {
		return nil, fmt.Errorf("%d bytes are too many for a push message", len(text))
	}
	shared, err := own.ECDH(theirs)
	if err != nil {
		return nil, err
	}
	mine := own.PublicKey().Bytes()
	first, err := hkdf.Key(sha256.New, shared, secret, "WebPush: info\x00"+string(theirs.Bytes())+string(mine), 32)
	if err != nil {
		return nil, err
	}
	key, err := hkdf.Key(sha256.New, first, salt, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Key(sha256.New, first, salt, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	out := binary.BigEndian.AppendUint32(append([]byte{}, salt...), 4096)
	out = append(append(out, byte(len(mine))), mine...)
	return gcm.Seal(out, nonce, append(append([]byte{}, text...), 2), nil), nil // 2 ends the last record
}

// pushKey is the key by which push services know this kode (VAPID, RFC 8292).
type pushKey struct{ *ecdsa.PrivateKey }

// pushKey returns the key of the user's kode, and makes one the first time. A browser binds
// a subscription to it, so it stays the same.
func (d *Door) pushKey() (pushKey, error) {
	path := filepath.Join(d.dir, "push-key.json")
	unlock, err := config.LockFile(path)
	if err != nil {
		return pushKey{}, err
	}
	defer unlock()
	var stored []byte
	if err := readState(path, &stored); err == nil {
		key, err := x509.ParseECPrivateKey(stored)
		return pushKey{key}, err
	} else if !errors.Is(err, fs.ErrNotExist) {
		return pushKey{}, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return pushKey{}, err
	}
	if stored, err = x509.MarshalECPrivateKey(key); err != nil {
		return pushKey{}, err
	}
	return pushKey{key}, writeState(path, stored)
}

// public is the key as a browser takes it.
func (k pushKey) public() (string, error) {
	point, err := k.PublicKey.Bytes()
	return b64.EncodeToString(point), err
}

// sign is the header that shows a push service who sends, for the host of endpoint alone and
// for a few hours.
func (k pushKey) sign(endpoint string, now time.Time) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(map[string]any{"aud": u.Scheme + "://" + u.Host, "exp": now.Add(6 * time.Hour).Unix(), "sub": pushContact})
	if err != nil {
		return "", err
	}
	token := b64.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`)) + "." + b64.EncodeToString(claims)
	sum := sha256.Sum256([]byte(token))
	r, sig, err := ecdsa.Sign(rand.Reader, k.PrivateKey, sum[:])
	if err != nil {
		return "", err
	}
	raw := make([]byte, 64)
	r.FillBytes(raw[:32])
	sig.FillBytes(raw[32:])
	public, err := k.public()
	return "vapid t=" + token + "." + b64.EncodeToString(raw) + ", k=" + public, err
}

// errUnsubscribed says that the browser takes no messages any more.
var errUnsubscribed = errors.New("the browser has ended its subscription")

// deliver sends one message to a device. topic has a later one take the place of it while the
// device is not reachable.
func (s *Server) deliver(ctx context.Context, to Subscription, key pushKey, text []byte, topic string, urgent bool) error {
	own, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	salt := make([]byte, 16)
	_, _ = rand.Read(salt) // it never fails
	body, err := to.seal(text, own, salt)
	if err != nil {
		return err
	}
	auth, err := key.sign(to.Endpoint, time.Now())
	if err != nil {
		return err
	}
	res, err := s.opts.Push.Fetch(ctx, httpclient.WebRequest{Method: http.MethodPost, URL: to.Endpoint, Body: body, NoRedirects: true, Headers: map[string]string{
		"Authorization": auth, "Content-Encoding": "aes128gcm", "Content-Type": "application/octet-stream",
		"TTL": "43200", "Topic": topic, "Urgency": map[bool]string{true: "high", false: "normal"}[urgent],
	}})
	if err != nil {
		return err
	}
	switch {
	case res.StatusCode == http.StatusNotFound || res.StatusCode == http.StatusGone:
		return errUnsubscribed
	case res.StatusCode/100 != 2:
		return fmt.Errorf("the push service of the browser: %w", httpclient.NewStatusError(&http.Response{StatusCode: res.StatusCode, Header: res.Header}, ""))
	}
	return nil
}

// NewPushClient is a client that goes to public addresses alone, and follows nobody.
func NewPushClient() *httpclient.WebClient {
	return httpclient.NewWebClient(httpclient.WebOptions{Timeout: pushTime, MaxBodyBytes: pushAnswer, NoRedirects: true, NoLoopback: true})
}
