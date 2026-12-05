package passkey

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var ctx = context.Background()

type fixture struct {
	rp    *RelyingParty
	now   *time.Time
	creds map[string]*Credential
}

func newFixture(t *testing.T, opts ...Option) *fixture {
	t.Helper()
	now := time.Now()
	f := &fixture{now: &now, creds: map[string]*Credential{}}
	base := []Option{WithRPName("Example"), WithOrigins("https://example.com"), WithClock(func() time.Time { return *f.now })}
	rp, err := New("example.com", append(base, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	f.rp = rp
	return f
}

func (f *fixture) lookup(_ context.Context, id, _ []byte) (*Credential, error) {
	c, ok := f.creds[string(id)]
	if !ok {
		return nil, errors.New("not found")
	}
	cp := *c
	return &cp, nil
}

var ada = User{ID: []byte("user-ada-0001"), Name: "ada@example.com", DisplayName: "Ada"}

func (f *fixture) register(t *testing.T, a *authenticator) *Credential {
	t.Helper()
	opts, err := f.rp.BeginRegistration(ctx, ada, nil)
	if err != nil {
		t.Fatal(err)
	}
	cred, err := f.rp.FinishRegistration(ctx, ada.ID, a.register(t, opts, ceremony{}))
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	f.creds[string(cred.ID)] = cred
	return cred
}

func (f *fixture) beginLogin(t *testing.T, scoped bool) *RequestOptions {
	t.Helper()
	var opts *RequestOptions
	var err error
	if scoped {
		var all []Credential
		for _, c := range f.creds {
			all = append(all, *c)
		}
		opts, err = f.rp.BeginLogin(ctx, ada.ID, all)
	} else {
		opts, err = f.rp.BeginDiscoverableLogin(ctx)
	}
	if err != nil {
		t.Fatal(err)
	}
	return opts
}

func TestCeremoniesPerAlgorithm(t *testing.T) {
	for _, alg := range []Algorithm{ES256, EdDSA, RS256} {
		t.Run(map[Algorithm]string{ES256: "ES256", EdDSA: "EdDSA", RS256: "RS256"}[alg], func(t *testing.T) {
			f := newFixture(t)
			a := newAuthenticator(t, alg)
			a.count = 7
			cred := f.register(t, a)
			if !bytes.Equal(cred.ID, a.credID) || cred.Algorithm != alg || cred.SignCount != 7 ||
				!bytes.Equal(cred.UserID, ada.ID) || !bytes.Equal(cred.AAGUID, a.aaguid) ||
				cred.AttestationFormat != "none" || !cred.UserVerified || len(cred.Transports) != 2 {
				t.Fatalf("credential %+v", cred)
			}
			if _, err := ParsePublicKey(cred.PublicKey); err != nil {
				t.Fatal(err)
			}

			for i, scoped := range []bool{true, false, true} {
				opts := f.beginLogin(t, scoped)
				got, err := f.rp.FinishLogin(ctx, a.login(t, opts, ceremony{}), f.lookup)
				if err != nil {
					t.Fatalf("login %d (scoped %v): %v", i, scoped, err)
				}
				if got.SignCount != a.count || !bytes.Equal(got.UserID, ada.ID) {
					t.Fatalf("login %d: %+v", i, got)
				}
				f.creds[string(got.ID)] = got
			}
		})
	}
}

func TestOptionsJSON(t *testing.T) {
	f := newFixture(t, WithResidentKey(ResidentKeyRequired), WithUserVerification(UVRequired), WithTimeout(time.Minute))
	existing := Credential{ID: []byte{0xfb, 0xff, 0x01}, Transports: []string{"usb"}}
	opts, err := f.rp.BeginRegistration(ctx, User{ID: []byte{1, 2, 3}, Name: "ada"}, []Credential{existing})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(opts)
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	sel := m["authenticatorSelection"].(map[string]any)
	user := m["user"].(map[string]any)
	ex := m["excludeCredentials"].([]any)[0].(map[string]any)
	if sel["residentKey"] != "required" || sel["requireResidentKey"] != true || sel["userVerification"] != "required" ||
		m["attestation"] != "none" || m["timeout"] != 60000.0 || user["id"] != "AQID" || user["displayName"] != "ada" ||
		ex["id"] != "-_8B" || ex["type"] != "public-key" || len(opts.Challenge) != 32 ||
		strings.Contains(string(raw), "=") || m["rp"].(map[string]any)["id"] != "example.com" {
		t.Fatalf("%s", raw)
	}
	if algs := m["pubKeyCredParams"].([]any); len(algs) != 3 || algs[0].(map[string]any)["alg"] != -8.0 {
		t.Fatalf("algorithms %v", algs)
	}

	disc, _ := f.rp.BeginDiscoverableLogin(ctx)
	raw, _ = json.Marshal(disc)
	if !strings.Contains(string(raw), `"allowCredentials":[]`) || !strings.Contains(string(raw), `"rpId":"example.com"`) {
		t.Fatalf("%s", raw)
	}
	if _, err := f.rp.BeginLogin(ctx, ada.ID, nil); err == nil {
		t.Fatal("scoped login without credentials accepted")
	}
	if _, err := f.rp.BeginRegistration(ctx, User{ID: make([]byte, 65), Name: "x"}, nil); err == nil {
		t.Fatal("65-byte user ID accepted")
	}
}

func TestRegistrationRejects(t *testing.T) {
	for _, c := range []struct {
		name string
		opts []Option
		c    ceremony
		user []byte
		alg  Algorithm
		want error
	}{
		{name: "wrong origin", c: ceremony{origin: "https://evil.example"}, want: ErrOrigin},
		{name: "subdomain not listed", c: ceremony{origin: "https://shop.example.com"}, want: ErrOrigin},
		{name: "http origin", c: ceremony{origin: "http://example.com"}, want: ErrOrigin},
		{name: "cross origin", c: ceremony{crossOrigin: true}, want: ErrOrigin},
		{name: "get type", c: ceremony{typ: "webauthn.get"}, want: ErrCeremony},
		{name: "wrong rp id", c: ceremony{rpID: "evil.example"}, want: ErrRPID},
		{name: "unknown challenge", c: ceremony{challenge: []byte("not-issued")}, want: ErrChallenge},
		{name: "no user presence", c: ceremony{flags: flags(flagAT | flagUV)}, want: ErrUserPresence},
		{name: "uv required", opts: []Option{WithUserVerification(UVRequired)}, c: ceremony{flags: flags(flagAT | flagUP)}, want: ErrUserVerification},
		{name: "other user", user: []byte("mallory"), want: ErrUserMismatch},
		{name: "rawId differs", c: ceremony{rawID: []byte("other-credential")}, want: ErrMalformed},
		{name: "none with statement", c: ceremony{attStmt: cmap{{"sig", []byte{1}}}}, want: ErrMalformed},
		{name: "statement not a map", c: ceremony{attStmt: []any{}}, want: ErrMalformed},
		{name: "trailing bytes", c: ceremony{trailing: []byte{0}}, want: ErrMalformed},
		{name: "bs without be", c: ceremony{flags: flags(flagAT | flagUP | flagUV | flagBS)}, want: ErrMalformed},
		{name: "no attested data", c: ceremony{mutateAuth: func(b []byte) []byte { return append(b[:32:32], b[32]&^flagAT, 0, 0, 0, 0) }}, want: ErrMalformed},
		{name: "truncated key", c: ceremony{mutateAuth: func(b []byte) []byte { return b[:len(b)-3] }}, want: ErrMalformed},
		{name: "alg not accepted", opts: []Option{WithAlgorithms(ES256)}, alg: EdDSA, want: ErrUnsupportedAlgorithm},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, c.opts...)
			alg := c.alg
			if alg == 0 {
				alg = ES256
			}
			opts, err := f.rp.BeginRegistration(ctx, ada, nil)
			if err != nil {
				t.Fatal(err)
			}
			user := ada.ID
			if c.user != nil {
				user = c.user
			}
			_, err = f.rp.FinishRegistration(ctx, user, newAuthenticator(t, alg).register(t, opts, c.c))
			if !errors.Is(err, c.want) {
				t.Fatalf("got %v, want %v", err, c.want)
			}
		})
	}
}

func TestRegistrationChallengeIsSingleUseAndExpires(t *testing.T) {
	f := newFixture(t)
	a := newAuthenticator(t, ES256)
	opts, _ := f.rp.BeginRegistration(ctx, ada, nil)
	body := a.register(t, opts, ceremony{})
	if _, err := f.rp.FinishRegistration(ctx, ada.ID, body); err != nil {
		t.Fatal(err)
	}
	if _, err := f.rp.FinishRegistration(ctx, ada.ID, body); !errors.Is(err, ErrChallenge) {
		t.Fatalf("replay: %v", err)
	}

	opts, _ = f.rp.BeginRegistration(ctx, ada, nil)
	if _, err := f.rp.FinishRegistration(ctx, ada.ID, a.register(t, opts, ceremony{origin: "https://evil.example"})); !errors.Is(err, ErrOrigin) {
		t.Fatal(err)
	}
	if _, err := f.rp.FinishRegistration(ctx, ada.ID, a.register(t, opts, ceremony{})); !errors.Is(err, ErrChallenge) {
		t.Fatalf("challenge survived a failed attempt: %v", err)
	}

	opts, _ = f.rp.BeginRegistration(ctx, ada, nil)
	*f.now = f.now.Add(DefaultTimeout)
	if _, err := f.rp.FinishRegistration(ctx, ada.ID, a.register(t, opts, ceremony{})); !errors.Is(err, ErrChallenge) {
		t.Fatalf("expired: %v", err)
	}
}

func TestWithClockDrivesDefaultChallengeStore(t *testing.T) {
	now := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	rp, err := New("example.com", WithRPName("Example"), WithOrigins("https://example.com"), WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	a := newAuthenticator(t, ES256)
	opts, err := rp.BeginRegistration(ctx, ada, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rp.FinishRegistration(ctx, ada.ID, a.register(t, opts, ceremony{})); err != nil {
		t.Fatalf("fixed clock: %v", err)
	}

	opts, _ = rp.BeginRegistration(ctx, ada, nil)
	now = now.Add(DefaultTimeout)
	if _, err := rp.FinishRegistration(ctx, ada.ID, a.register(t, opts, ceremony{})); !errors.Is(err, ErrChallenge) {
		t.Fatalf("expired: %v", err)
	}
}

func TestLoginRejects(t *testing.T) {
	type tc struct {
		name   string
		opts   []Option
		scoped bool
		c      ceremony
		setup  func(f *fixture, cred *Credential)
		want   error
	}
	cases := []tc{
		{name: "wrong origin", c: ceremony{origin: "https://evil.example"}, want: ErrOrigin},
		{name: "dynamic origin denies", opts: []Option{WithAllowedOrigin(func(o string) bool { return o == "https://shop.example.com" })}, c: ceremony{origin: "https://blog.example.com"}, want: ErrOrigin},
		{name: "cross origin", c: ceremony{crossOrigin: true}, want: ErrOrigin},
		{name: "wrong rp id hash", c: ceremony{rpID: "example.org"}, want: ErrRPID},
		{name: "create type", c: ceremony{typ: "webauthn.create"}, want: ErrCeremony},
		{name: "unknown challenge", c: ceremony{challenge: []byte("forged-challenge")}, want: ErrChallenge},
		{name: "tampered counter", c: ceremony{mutateAuth: func(b []byte) []byte { b[36]++; return b }}, want: ErrSignature},
		{name: "tampered flags", c: ceremony{mutateAuth: func(b []byte) []byte { b[32] |= flagBE; b[32] &^= flagBE; b[32] ^= 0x02; return b }}, want: ErrSignature},
		{name: "tampered signature", c: ceremony{mutateSig: func(s []byte) []byte { s[len(s)-1] ^= 1; return s }}, want: ErrSignature},
		{name: "empty signature", c: ceremony{mutateSig: func([]byte) []byte { return nil }}, want: ErrSignature},
		{name: "no user presence", c: ceremony{flags: flags(flagUV)}, want: ErrUserPresence},
		{name: "uv required", opts: []Option{WithUserVerification(UVRequired)}, c: ceremony{flags: flags(flagUP)}, want: ErrUserVerification},
		{name: "attested data in assertion", c: ceremony{flags: flags(flagUP | flagUV | flagAT)}, want: ErrMalformed},
		{name: "backup eligibility changed", c: ceremony{flags: flags(flagUP | flagUV | flagBE)}, want: ErrMalformed},
		{name: "discoverable without handle", c: ceremony{noHandle: true}, want: ErrUserMismatch},
		{name: "handle of another user", c: ceremony{userHandle: []byte("mallory")}, want: ErrUserMismatch},
		{name: "scoped handle of another user", scoped: true, c: ceremony{userHandle: []byte("mallory")}, want: ErrUserMismatch},
		{name: "credential of another user", setup: func(f *fixture, c *Credential) { c.UserID = []byte("mallory") }, want: ErrUserMismatch},
		{name: "unknown credential", setup: func(f *fixture, c *Credential) { delete(f.creds, string(c.ID)) }, want: ErrUnknownCredential},
		{name: "clone equal count", setup: func(f *fixture, c *Credential) { c.SignCount = 5 }, c: ceremony{count: count(5)}, want: ErrCloneDetected},
		{name: "clone lower count", setup: func(f *fixture, c *Credential) { c.SignCount = 5 }, c: ceremony{count: count(3)}, want: ErrCloneDetected},
		{name: "clone count reset to zero", setup: func(f *fixture, c *Credential) { c.SignCount = 5 }, c: ceremony{count: count(0)}, want: ErrCloneDetected},
		{name: "corrupt stored key", setup: func(f *fixture, c *Credential) { c.PublicKey = c.PublicKey[:10] }, want: ErrMalformed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t, c.opts...)
			a := newAuthenticator(t, ES256)
			cred := f.register(t, a)
			if c.setup != nil {
				c.setup(f, cred)
			}
			opts := f.beginLogin(t, c.scoped)
			_, err := f.rp.FinishLogin(ctx, a.login(t, opts, c.c), f.lookup)
			if !errors.Is(err, c.want) {
				t.Fatalf("got %v, want %v", err, c.want)
			}
		})
	}
}

func TestLoginRejectsCredentialOutsideAllowList(t *testing.T) {
	f := newFixture(t)
	a := newAuthenticator(t, ES256)
	f.register(t, a)
	opts, err := f.rp.BeginLogin(ctx, ada.ID, []Credential{{ID: []byte("another-key")}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.rp.FinishLogin(ctx, a.login(t, opts, ceremony{}), f.lookup); !errors.Is(err, ErrUnknownCredential) {
		t.Fatalf("got %v", err)
	}
}

func TestSignCountRules(t *testing.T) {
	for _, c := range []struct {
		stored, got uint32
		ok          bool
	}{
		{0, 0, true},
		{0, 1, true},
		{5, 6, true},
		{5, 1 << 31, true},
		{5, 5, false},
		{5, 0, false},
		{1, 0, false},
	} {
		f := newFixture(t)
		a := newAuthenticator(t, EdDSA)
		cred := f.register(t, a)
		cred.SignCount = c.stored
		opts := f.beginLogin(t, false)
		got, err := f.rp.FinishLogin(ctx, a.login(t, opts, ceremony{count: count(c.got)}), f.lookup)
		if c.ok != (err == nil) || (!c.ok && !errors.Is(err, ErrCloneDetected)) {
			t.Fatalf("stored %d got %d: %v", c.stored, c.got, err)
		}
		if c.ok && got.SignCount != c.got {
			t.Fatalf("stored %d got %d: new count %d", c.stored, c.got, got.SignCount)
		}
	}
}

func TestSyncedPasskeyZeroCounterAndBackupState(t *testing.T) {
	f := newFixture(t)
	a := newAuthenticator(t, ES256)
	opts, _ := f.rp.BeginRegistration(ctx, ada, nil)
	be := flags(flagUP | flagUV | flagAT | flagBE | flagBS)
	cred, err := f.rp.FinishRegistration(ctx, ada.ID, a.register(t, opts, ceremony{flags: be, count: count(0)}))
	if err != nil || !cred.BackupEligible || !cred.BackupState || cred.SignCount != 0 {
		t.Fatalf("%+v %v", cred, err)
	}
	f.creds[string(cred.ID)] = cred
	for range 3 {
		opts := f.beginLogin(t, false)
		got, err := f.rp.FinishLogin(ctx, a.login(t, opts, ceremony{flags: flags(flagUP | flagUV | flagBE), count: count(0)}), f.lookup)
		if err != nil || got.SignCount != 0 || got.BackupState {
			t.Fatalf("%+v %v", got, err)
		}
		f.creds[string(got.ID)] = got
	}
}

func TestLoginReplayAndCeremonySwap(t *testing.T) {
	f := newFixture(t)
	a := newAuthenticator(t, ES256)
	f.register(t, a)

	opts := f.beginLogin(t, false)
	body := a.login(t, opts, ceremony{})
	if _, err := f.rp.FinishLogin(ctx, body, f.lookup); err != nil {
		t.Fatal(err)
	}
	if _, err := f.rp.FinishLogin(ctx, body, f.lookup); !errors.Is(err, ErrChallenge) {
		t.Fatalf("replay: %v", err)
	}

	reg, _ := f.rp.BeginRegistration(ctx, ada, nil)
	asLogin := &RequestOptions{Challenge: reg.Challenge}
	if _, err := f.rp.FinishLogin(ctx, a.login(t, asLogin, ceremony{}), f.lookup); !errors.Is(err, ErrCeremony) {
		t.Fatalf("registration challenge used for login: %v", err)
	}
	login := f.beginLogin(t, false)
	asReg := &CreationOptions{Challenge: login.Challenge, User: UserEntity{ID: ada.ID}}
	if _, err := f.rp.FinishRegistration(ctx, ada.ID, newAuthenticator(t, ES256).register(t, asReg, ceremony{})); !errors.Is(err, ErrCeremony) {
		t.Fatalf("login challenge used for registration: %v", err)
	}

	opts = f.beginLogin(t, false)
	*f.now = f.now.Add(DefaultTimeout + time.Second)
	if _, err := f.rp.FinishLogin(ctx, a.login(t, opts, ceremony{}), f.lookup); !errors.Is(err, ErrChallenge) {
		t.Fatalf("expired: %v", err)
	}
}

func TestDynamicOrigin(t *testing.T) {
	allow := func(o string) bool { return strings.HasSuffix(o, ".example.com") && strings.HasPrefix(o, "https://") }
	f := newFixture(t, WithAllowedOrigin(allow))
	a := newAuthenticator(t, EdDSA)
	opts, _ := f.rp.BeginRegistration(ctx, ada, nil)
	cred, err := f.rp.FinishRegistration(ctx, ada.ID, a.register(t, opts, ceremony{origin: "https://shop.example.com"}))
	if err != nil {
		t.Fatal(err)
	}
	f.creds[string(cred.ID)] = cred
	login := f.beginLogin(t, true)
	if _, err := f.rp.FinishLogin(ctx, a.login(t, login, ceremony{origin: "https://blog.example.com"}), f.lookup); err != nil {
		t.Fatal(err)
	}
	login = f.beginLogin(t, true)
	if _, err := f.rp.FinishLogin(ctx, a.login(t, login, ceremony{origin: "https://example.com"}), f.lookup); err != nil {
		t.Fatalf("listed origin: %v", err)
	}
	login = f.beginLogin(t, true)
	if _, err := f.rp.FinishLogin(ctx, a.login(t, login, ceremony{origin: "http://shop.example.com"}), f.lookup); !errors.Is(err, ErrOrigin) {
		t.Fatalf("http origin: %v", err)
	}

	only, err := New("example.com", WithAllowedOrigin(allow))
	if err != nil || len(only.origins) != 0 {
		t.Fatalf("validator alone should not add a default origin: %v %v", only.origins, err)
	}
}

func TestNewValidates(t *testing.T) {
	for name, c := range map[string]struct {
		id   string
		opts []Option
	}{
		"empty id":     {"", nil},
		"id with port": {"example.com:443", nil},
		"id as url":    {"https://example.com", nil},
		"bad origin":   {"example.com", []Option{WithOrigins("example.com")}},
		"origin path":  {"example.com", []Option{WithOrigins("https://example.com/login")}},
		"bad uv":       {"example.com", []Option{WithUserVerification("always")}},
		"bad rk":       {"example.com", []Option{WithResidentKey("maybe")}},
		"no algs":      {"example.com", []Option{WithAlgorithms()}},
		"bad alg":      {"example.com", []Option{WithAlgorithms(-35)}},
		"zero timeout": {"example.com", []Option{WithTimeout(0)}},
	} {
		if _, err := New(c.id, c.opts...); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	rp, err := New("Example.COM", WithOrigins("HTTPS://Example.com/"))
	if err != nil || rp.ID() != "example.com" || rp.origins[0] != "https://example.com" || rp.name != "example.com" {
		t.Fatalf("%v %+v", err, rp)
	}
}

func TestMalformedResponses(t *testing.T) {
	f := newFixture(t)
	a := newAuthenticator(t, ES256)
	f.register(t, a)
	for name, body := range map[string]string{
		"not json":        "{",
		"wrong type":      `{"id":"AQ","rawId":"AQ","type":"password","response":{}}`,
		"id mismatch":     `{"id":"Ag","rawId":"AQ","type":"public-key","response":{}}`,
		"bad base64":      `{"id":"AQ","rawId":"!!","type":"public-key","response":{}}`,
		"no client data":  `{"id":"AQ","rawId":"AQ","type":"public-key","response":{}}`,
		"client not json": `{"id":"AQ","rawId":"AQ","type":"public-key","response":{"clientDataJSON":"AQ"}}`,
	} {
		if _, err := f.rp.FinishLogin(ctx, []byte(body), f.lookup); !errors.Is(err, ErrMalformed) {
			t.Errorf("login %s: %v", name, err)
		}
		if _, err := f.rp.FinishRegistration(ctx, ada.ID, []byte(body)); !errors.Is(err, ErrMalformed) {
			t.Errorf("registration %s: %v", name, err)
		}
	}
}

func TestMemoryChallengeStore(t *testing.T) {
	s := NewMemoryChallengeStore(2)
	now := time.Now()
	s.now = func() time.Time { return now }
	put := func(ch string, ttl time.Duration) error {
		return s.Put(ctx, Session{Challenge: []byte(ch), Expires: now.Add(ttl)})
	}
	if put("a", time.Minute) != nil || put("b", time.Second) != nil {
		t.Fatal("put failed")
	}
	if err := put("c", time.Minute); !errors.Is(err, ErrChallengeStoreFull) {
		t.Fatalf("over limit: %v", err)
	}
	now = now.Add(2 * time.Second)
	if err := put("c", time.Minute); err != nil {
		t.Fatalf("expired entry not pruned: %v", err)
	}
	if _, err := s.Take(ctx, []byte("b")); !errors.Is(err, ErrChallenge) {
		t.Fatalf("expired taken: %v", err)
	}
	if _, err := s.Take(ctx, []byte("a")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Take(ctx, []byte("a")); !errors.Is(err, ErrChallenge) {
		t.Fatalf("second take: %v", err)
	}

	big := NewMemoryChallengeStore(0)
	if err := big.Put(ctx, Session{Challenge: []byte("x"), Expires: time.Now().Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			if _, err := big.Take(ctx, []byte("x")); err == nil {
				wins.Add(1)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d concurrent takes succeeded", wins.Load())
	}
}

func TestBytesJSON(t *testing.T) {
	var b Bytes
	for _, in := range []string{`"-_8B"`, `"-_8B"`, `"AQI="`} {
		if err := json.Unmarshal([]byte(in), &b); err != nil {
			t.Fatalf("%s: %v", in, err)
		}
	}
	if err := json.Unmarshal([]byte(`"+/8B"`), &b); err == nil {
		t.Fatal("standard alphabet accepted")
	}
}
