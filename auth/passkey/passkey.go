// Package passkey implements the WebAuthn Level 3 registration and
// authentication ceremonies for passkeys and security keys, server side. It
// verifies ES256, EdDSA (Ed25519), and RS256 credentials, supports
// discoverable (usernameless) and user-scoped login, and detects cloned
// authenticators from signature counters. It depends only on the standard
// library and builds with CGO_ENABLED=0.
//
//	rp, _ := passkey.New("example.com", passkey.WithRPName("Example"),
//		passkey.WithOrigins("https://example.com"))
//
//	opts, _ := rp.BeginRegistration(ctx, passkey.User{ID: u.Handle, Name: u.Email}, u.Passkeys)
//	// send opts to PublicKeyCredential.parseCreationOptionsFromJSON, then
//	// post credential.toJSON() back:
//	cred, err := rp.FinishRegistration(ctx, u.Handle, body)
//
//	opts, _ := rp.BeginDiscoverableLogin(ctx)
//	cred, err := rp.FinishLogin(ctx, body, lookup)
//	// persist cred.SignCount and cred.BackupState, then sign in cred.UserID
//
// Attestation statements are not verified: the relying party asks for
// attestation "none", so the result says nothing about the authenticator's
// make or model.
package passkey

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
)

// Errors returned by the Finish methods, wrapped with detail.
var (
	// ErrMalformed means the response, client data, attestation object, or
	// authenticator data could not be parsed.
	ErrMalformed = errors.New("passkey: malformed response")
	// ErrChallenge means the challenge is unknown, expired, or already used.
	ErrChallenge = errors.New("passkey: unknown or expired challenge")
	// ErrCeremony means a registration response was sent to login or the
	// other way round.
	ErrCeremony = errors.New("passkey: wrong ceremony")
	// ErrOrigin means the client data origin is not allowed, or the
	// credential was used from a cross-origin frame.
	ErrOrigin = errors.New("passkey: origin not allowed")
	// ErrRPID means the authenticator signed for another relying party ID.
	ErrRPID = errors.New("passkey: relying party ID mismatch")
	// ErrUserPresence means the authenticator did not report user presence.
	ErrUserPresence = errors.New("passkey: user not present")
	// ErrUserVerification means user verification was required and the
	// authenticator did not perform it.
	ErrUserVerification = errors.New("passkey: user not verified")
	// ErrSignature means the assertion signature does not verify.
	ErrSignature = errors.New("passkey: bad signature")
	// ErrCloneDetected means the signature counter did not increase, which
	// suggests a cloned authenticator. Flag or disable the credential.
	ErrCloneDetected = errors.New("passkey: signature counter did not increase; possible cloned authenticator")
	// ErrUnknownCredential means the credential is not allowed for this
	// login or the lookup did not find it.
	ErrUnknownCredential = errors.New("passkey: unknown credential")
	// ErrUserMismatch means the response belongs to a different user than
	// the ceremony was begun for.
	ErrUserMismatch = errors.New("passkey: user mismatch")
	// ErrUnsupportedAlgorithm means the credential key uses an algorithm
	// this relying party does not accept.
	ErrUnsupportedAlgorithm = errors.New("passkey: unsupported algorithm")
)

// UserVerification is the WebAuthn user verification requirement.
type UserVerification string

// User verification requirements.
const (
	UVRequired    UserVerification = "required"
	UVPreferred   UserVerification = "preferred"
	UVDiscouraged UserVerification = "discouraged"
)

// ResidentKey is the WebAuthn discoverable credential requirement.
type ResidentKey string

// Discoverable credential requirements. Passkeys are discoverable
// credentials; ask for ResidentKeyRequired to support usernameless login
// only.
const (
	ResidentKeyRequired    ResidentKey = "required"
	ResidentKeyPreferred   ResidentKey = "preferred"
	ResidentKeyDiscouraged ResidentKey = "discouraged"
)

// DefaultTimeout is how long a ceremony may take.
const DefaultTimeout = 5 * time.Minute

const challengeLen = 32

// Bytes is binary data that marshals to JSON as unpadded base64url, the
// encoding of the WebAuthn JSON serialization.
type Bytes []byte

// MarshalJSON implements json.Marshaler.
func (b Bytes) MarshalJSON() ([]byte, error) {
	return json.Marshal(base64.RawURLEncoding.EncodeToString(b))
}

// UnmarshalJSON implements json.Unmarshaler. It also accepts padding.
func (b *Bytes) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	d, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
	if err != nil {
		return err
	}
	*b = d
	return nil
}

// User is the account a credential is registered to.
type User struct {
	// ID is the user handle: 1 to 64 opaque bytes with no personal data.
	// NewUserHandle makes one. Keep it with the user; discoverable logins
	// return it.
	ID []byte
	// Name is the account identifier the user picks the passkey by, such as
	// an email address.
	Name string
	// DisplayName is a friendly name. It defaults to Name.
	DisplayName string
}

// NewUserHandle returns a random 32-byte user handle.
func NewUserHandle() ([]byte, error) {
	b := make([]byte, 32)
	_, err := rand.Read(b)
	return b, err
}

// Credential is a registered public key credential, the record to store.
// Update SignCount, BackupState, and UserVerified from each FinishLogin.
type Credential struct {
	ID                []byte    `json:"id"`
	PublicKey         []byte    `json:"publicKey"` // COSE_Key
	Algorithm         Algorithm `json:"algorithm"`
	SignCount         uint32    `json:"signCount"`
	UserID            []byte    `json:"userId"`
	Transports        []string  `json:"transports,omitempty"`
	AAGUID            []byte    `json:"aaguid,omitempty"`
	BackupEligible    bool      `json:"backupEligible"`
	BackupState       bool      `json:"backupState"`
	UserVerified      bool      `json:"userVerified"`
	AttestationFormat string    `json:"attestationFormat,omitempty"`
}

// CredentialLookup returns the stored credential with the given ID.
// userHandle is the user handle the authenticator returned, empty for some
// user-scoped logins. Return an error, or nil, when there is none.
type CredentialLookup func(ctx context.Context, credentialID, userHandle []byte) (*Credential, error)

// RPEntity names the relying party in creation options.
type RPEntity struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// UserEntity is the user in creation options.
type UserEntity struct {
	ID          Bytes  `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
}

// CredentialParameter is one acceptable key type.
type CredentialParameter struct {
	Type string    `json:"type"`
	Alg  Algorithm `json:"alg"`
}

// CredentialDescriptor names an existing credential.
type CredentialDescriptor struct {
	Type       string   `json:"type"`
	ID         Bytes    `json:"id"`
	Transports []string `json:"transports,omitempty"`
}

// AuthenticatorSelection states the authenticator requirements.
type AuthenticatorSelection struct {
	ResidentKey        ResidentKey      `json:"residentKey"`
	RequireResidentKey bool             `json:"requireResidentKey"`
	UserVerification   UserVerification `json:"userVerification"`
}

// CreationOptions is PublicKeyCredentialCreationOptionsJSON: pass it to
// PublicKeyCredential.parseCreationOptionsFromJSON in the browser.
type CreationOptions struct {
	RP                     RPEntity               `json:"rp"`
	User                   UserEntity             `json:"user"`
	Challenge              Bytes                  `json:"challenge"`
	PubKeyCredParams       []CredentialParameter  `json:"pubKeyCredParams"`
	Timeout                int64                  `json:"timeout"`
	ExcludeCredentials     []CredentialDescriptor `json:"excludeCredentials"`
	AuthenticatorSelection AuthenticatorSelection `json:"authenticatorSelection"`
	Attestation            string                 `json:"attestation"`
	Extensions             map[string]any         `json:"extensions,omitempty"`
}

// RequestOptions is PublicKeyCredentialRequestOptionsJSON: pass it to
// PublicKeyCredential.parseRequestOptionsFromJSON in the browser.
type RequestOptions struct {
	Challenge        Bytes                  `json:"challenge"`
	Timeout          int64                  `json:"timeout"`
	RPID             string                 `json:"rpId"`
	AllowCredentials []CredentialDescriptor `json:"allowCredentials"`
	UserVerification UserVerification       `json:"userVerification"`
}

// Option configures a RelyingParty.
type Option func(*RelyingParty)

// WithRPName sets the name authenticators show. It defaults to the RP ID.
func WithRPName(name string) Option { return func(rp *RelyingParty) { rp.name = name } }

// WithOrigins sets the exact origins, such as "https://example.com", that
// ceremonies may run on. Without this option or WithAllowedOrigin the only
// origin is https://<rpID>.
func WithOrigins(origins ...string) Option {
	return func(rp *RelyingParty) { rp.rawOrigins = append(rp.rawOrigins, origins...) }
}

// WithAllowedOrigin sets a function that decides origins not listed by
// WithOrigins, for apps served on many hosts under one RP ID. It receives
// the origin as the browser serialized it, such as
// "https://shop.example.com". It is the final word: check the scheme and
// host yourself.
func WithAllowedOrigin(fn func(origin string) bool) Option {
	return func(rp *RelyingParty) { rp.allowOrigin = fn }
}

// WithUserVerification sets the user verification requirement. The default
// is UVPreferred; UVRequired also makes the Finish methods reject responses
// without the UV flag.
func WithUserVerification(uv UserVerification) Option {
	return func(rp *RelyingParty) { rp.uv = uv }
}

// WithResidentKey sets the discoverable credential requirement for
// registration. The default is ResidentKeyPreferred.
func WithResidentKey(rk ResidentKey) Option { return func(rp *RelyingParty) { rp.rk = rk } }

// WithTimeout sets how long a ceremony may take. The default is
// DefaultTimeout.
func WithTimeout(d time.Duration) Option { return func(rp *RelyingParty) { rp.timeout = d } }

// WithAlgorithms sets the accepted algorithms in order of preference. The
// default is DefaultAlgorithms.
func WithAlgorithms(algs ...Algorithm) Option {
	return func(rp *RelyingParty) { rp.algs = slices.Clone(algs) }
}

// WithChallengeStore sets where sessions are kept between Begin and Finish.
// The default is a MemoryChallengeStore, which works only in one process.
func WithChallengeStore(s ChallengeStore) Option {
	return func(rp *RelyingParty) { rp.store = s }
}

// WithClock sets the clock, for deterministic tests.
func WithClock(now func() time.Time) Option {
	return func(rp *RelyingParty) {
		if now != nil {
			rp.now = now
		}
	}
}

// RelyingParty runs WebAuthn ceremonies for one RP ID. It is safe for
// concurrent use.
type RelyingParty struct {
	id          string
	idHash      [32]byte
	name        string
	rawOrigins  []string
	origins     []string
	allowOrigin func(string) bool
	uv          UserVerification
	rk          ResidentKey
	timeout     time.Duration
	algs        []Algorithm
	store       ChallengeStore
	now         func() time.Time
}

// New returns a RelyingParty for rpID, a registrable domain such as
// "example.com" that every origin is the same as or a subdomain of.
func New(rpID string, opts ...Option) (*RelyingParty, error) {
	rpID = strings.ToLower(strings.TrimSpace(rpID))
	if rpID == "" || strings.ContainsAny(rpID, ":/?#@ ") {
		return nil, fmt.Errorf("passkey: invalid RP ID %q", rpID)
	}
	rp := &RelyingParty{
		id: rpID, idHash: sha256.Sum256([]byte(rpID)), name: rpID,
		uv: UVPreferred, rk: ResidentKeyPreferred, timeout: DefaultTimeout,
		algs: DefaultAlgorithms, now: time.Now,
	}
	for _, o := range opts {
		o(rp)
	}
	for _, o := range rp.rawOrigins {
		n, err := normalizeOrigin(o)
		if err != nil {
			return nil, err
		}
		rp.origins = append(rp.origins, n)
	}
	if len(rp.origins) == 0 && rp.allowOrigin == nil {
		rp.origins = []string{"https://" + rpID}
	}
	switch rp.uv {
	case UVRequired, UVPreferred, UVDiscouraged:
	default:
		return nil, fmt.Errorf("passkey: invalid user verification %q", rp.uv)
	}
	switch rp.rk {
	case ResidentKeyRequired, ResidentKeyPreferred, ResidentKeyDiscouraged:
	default:
		return nil, fmt.Errorf("passkey: invalid resident key %q", rp.rk)
	}
	if rp.timeout <= 0 {
		return nil, errors.New("passkey: timeout must be positive")
	}
	if len(rp.algs) == 0 {
		return nil, errors.New("passkey: no algorithms")
	}
	for _, a := range rp.algs {
		if a != ES256 && a != EdDSA && a != RS256 {
			return nil, fmt.Errorf("%w: %d", ErrUnsupportedAlgorithm, a)
		}
	}
	if rp.store == nil {
		s := NewMemoryChallengeStore(0)
		s.now = rp.now
		rp.store = s
	}
	return rp, nil
}

func normalizeOrigin(o string) (string, error) {
	u, err := url.Parse(o)
	if err != nil || u.Scheme == "" || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.User != nil {
		return "", fmt.Errorf("passkey: invalid origin %q", o)
	}
	return strings.ToLower(u.Scheme + "://" + u.Host), nil
}

// ID returns the RP ID.
func (rp *RelyingParty) ID() string { return rp.id }

func (rp *RelyingParty) originAllowed(origin string) bool {
	if slices.Contains(rp.origins, origin) {
		return true
	}
	return rp.allowOrigin != nil && rp.allowOrigin(origin)
}

func (rp *RelyingParty) begin(ctx context.Context, s Session) (Session, error) {
	s.Challenge = make([]byte, challengeLen)
	if _, err := rand.Read(s.Challenge); err != nil {
		return s, err
	}
	s.UserVerification = rp.uv
	s.Expires = rp.now().Add(rp.timeout)
	return s, rp.store.Put(ctx, s)
}

func descriptors(creds []Credential) []CredentialDescriptor {
	out := make([]CredentialDescriptor, 0, len(creds))
	for _, c := range creds {
		out = append(out, CredentialDescriptor{Type: "public-key", ID: c.ID, Transports: c.Transports})
	}
	return out
}

// BeginRegistration starts registering a passkey for user. exclude lists
// the user's existing credentials so an authenticator that already holds
// one is not registered twice.
func (rp *RelyingParty) BeginRegistration(ctx context.Context, user User, exclude []Credential) (*CreationOptions, error) {
	if len(user.ID) == 0 || len(user.ID) > 64 {
		return nil, errors.New("passkey: user ID must be 1 to 64 bytes")
	}
	if user.Name == "" {
		return nil, errors.New("passkey: user name is required")
	}
	if user.DisplayName == "" {
		user.DisplayName = user.Name
	}
	s, err := rp.begin(ctx, Session{Ceremony: Registration, UserID: slices.Clone(user.ID)})
	if err != nil {
		return nil, err
	}
	params := make([]CredentialParameter, len(rp.algs))
	for i, a := range rp.algs {
		params[i] = CredentialParameter{Type: "public-key", Alg: a}
	}
	return &CreationOptions{
		RP:                 RPEntity{ID: rp.id, Name: rp.name},
		User:               UserEntity{ID: user.ID, Name: user.Name, DisplayName: user.DisplayName},
		Challenge:          s.Challenge,
		PubKeyCredParams:   params,
		Timeout:            rp.timeout.Milliseconds(),
		ExcludeCredentials: descriptors(exclude),
		AuthenticatorSelection: AuthenticatorSelection{
			ResidentKey:        rp.rk,
			RequireResidentKey: rp.rk == ResidentKeyRequired,
			UserVerification:   rp.uv,
		},
		Attestation: "none",
		Extensions:  map[string]any{"credProps": true},
	}, nil
}

// BeginDiscoverableLogin starts a usernameless login: the browser offers
// every passkey it holds for this RP ID.
func (rp *RelyingParty) BeginDiscoverableLogin(ctx context.Context) (*RequestOptions, error) {
	return rp.beginLogin(ctx, nil, nil)
}

// BeginLogin starts a login scoped to one user and their credentials.
func (rp *RelyingParty) BeginLogin(ctx context.Context, userID []byte, creds []Credential) (*RequestOptions, error) {
	if len(userID) == 0 || len(creds) == 0 {
		return nil, errors.New("passkey: a scoped login needs a user ID and credentials")
	}
	return rp.beginLogin(ctx, userID, creds)
}

func (rp *RelyingParty) beginLogin(ctx context.Context, userID []byte, creds []Credential) (*RequestOptions, error) {
	sess := Session{Ceremony: Login, UserID: slices.Clone(userID)}
	for _, c := range creds {
		sess.AllowedCredentials = append(sess.AllowedCredentials, slices.Clone(c.ID))
	}
	s, err := rp.begin(ctx, sess)
	if err != nil {
		return nil, err
	}
	return &RequestOptions{
		Challenge:        s.Challenge,
		Timeout:          rp.timeout.Milliseconds(),
		RPID:             rp.id,
		AllowCredentials: descriptors(creds),
		UserVerification: rp.uv,
	}, nil
}

type clientData struct {
	Type        string `json:"type"`
	Challenge   string `json:"challenge"`
	Origin      string `json:"origin"`
	CrossOrigin bool   `json:"crossOrigin"`
}

// session decodes clientDataJSON, takes its session from the store, and
// checks the ceremony, expiry, and origin. The session is consumed even when
// a later check fails, so a challenge is never tried twice.
func (rp *RelyingParty) session(ctx context.Context, raw []byte, want Ceremony) (Session, error) {
	var cd clientData
	if err := json.Unmarshal(raw, &cd); err != nil {
		return Session{}, fmt.Errorf("%w: client data: %v", ErrMalformed, err)
	}
	ch, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(cd.Challenge, "="))
	if err != nil || len(ch) == 0 {
		return Session{}, fmt.Errorf("%w: client data challenge", ErrMalformed)
	}
	s, err := rp.store.Take(ctx, ch)
	if err != nil {
		return Session{}, err
	}
	if !rp.now().Before(s.Expires) {
		return Session{}, ErrChallenge
	}
	if Ceremony(cd.Type) != want || s.Ceremony != want {
		return Session{}, fmt.Errorf("%w: client data type %q, session %q, want %q", ErrCeremony, cd.Type, s.Ceremony, want)
	}
	if cd.CrossOrigin {
		return Session{}, fmt.Errorf("%w: cross-origin request", ErrOrigin)
	}
	if !rp.originAllowed(cd.Origin) {
		return Session{}, fmt.Errorf("%w: %q", ErrOrigin, cd.Origin)
	}
	return s, nil
}

func (rp *RelyingParty) checkFlags(a *authData, s Session) error {
	if !bytes.Equal(a.rpIDHash, rp.idHash[:]) {
		return ErrRPID
	}
	if a.flags&flagUP == 0 {
		return ErrUserPresence
	}
	if s.UserVerification == UVRequired && a.flags&flagUV == 0 {
		return ErrUserVerification
	}
	return nil
}

type credentialJSON struct {
	ID    string `json:"id"`
	RawID Bytes  `json:"rawId"`
	Type  string `json:"type"`
}

func (c credentialJSON) check() error {
	if c.Type != "public-key" || len(c.RawID) == 0 || c.ID != base64.RawURLEncoding.EncodeToString(c.RawID) {
		return fmt.Errorf("%w: credential id, rawId, or type", ErrMalformed)
	}
	return nil
}

type registrationJSON struct {
	credentialJSON
	Response struct {
		ClientDataJSON    Bytes    `json:"clientDataJSON"`
		AttestationObject Bytes    `json:"attestationObject"`
		Transports        []string `json:"transports"`
	} `json:"response"`
}

// FinishRegistration verifies the JSON of a registration
// PublicKeyCredential (credential.toJSON()) for the user the ceremony was
// begun for, and returns the credential to store. Check that no stored
// credential has the same ID before saving it.
func (rp *RelyingParty) FinishRegistration(ctx context.Context, userID []byte, response []byte) (*Credential, error) {
	var r registrationJSON
	if err := json.Unmarshal(response, &r); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	if err := r.check(); err != nil {
		return nil, err
	}
	s, err := rp.session(ctx, r.Response.ClientDataJSON, Registration)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(s.UserID, userID) {
		return nil, ErrUserMismatch
	}

	v, n, err := cborDecode(r.Response.AttestationObject)
	att, ok := v.(cborMap)
	if err != nil || !ok || n != len(r.Response.AttestationObject) {
		return nil, fmt.Errorf("%w: attestation object", ErrMalformed)
	}
	format, _ := att.text("fmt")
	stmt, stmtOK := att.get("attStmt")
	rawAuth, _ := att.bytes("authData")
	stmtMap, isMap := stmt.(cborMap)
	if format == "" || !stmtOK || !isMap {
		return nil, fmt.Errorf("%w: attestation object fields", ErrMalformed)
	}
	if format == "none" && len(stmtMap) != 0 {
		return nil, fmt.Errorf("%w: none attestation with a statement", ErrMalformed)
	}

	a, err := parseAuthData(rawAuth, true)
	if err != nil {
		return nil, err
	}
	if err := rp.checkFlags(a, s); err != nil {
		return nil, err
	}
	if !bytes.Equal(a.credID, r.RawID) {
		return nil, fmt.Errorf("%w: credential ID differs from rawId", ErrMalformed)
	}
	if !slices.Contains(rp.algs, a.key.Algorithm) {
		return nil, fmt.Errorf("%w: %d", ErrUnsupportedAlgorithm, a.key.Algorithm)
	}
	return &Credential{
		ID:                slices.Clone(a.credID),
		PublicKey:         slices.Clone(a.pubKey),
		Algorithm:         a.key.Algorithm,
		SignCount:         a.signCount,
		UserID:            s.UserID,
		Transports:        r.Response.Transports,
		AAGUID:            slices.Clone(a.aaguid),
		BackupEligible:    a.flags&flagBE != 0,
		BackupState:       a.flags&flagBS != 0,
		UserVerified:      a.flags&flagUV != 0,
		AttestationFormat: format,
	}, nil
}

type loginJSON struct {
	credentialJSON
	Response struct {
		ClientDataJSON    Bytes `json:"clientDataJSON"`
		AuthenticatorData Bytes `json:"authenticatorData"`
		Signature         Bytes `json:"signature"`
		UserHandle        Bytes `json:"userHandle"`
	} `json:"response"`
}

// FinishLogin verifies the JSON of an authentication PublicKeyCredential
// and returns the stored credential, updated with the new signature count,
// backup state, and user verification. Persist it, then sign in
// Credential.UserID.
//
// When the stored or the new signature count is non-zero, a new count that
// is not greater than the stored one fails with ErrCloneDetected. Synced
// passkeys always report 0 and pass.
func (rp *RelyingParty) FinishLogin(ctx context.Context, response []byte, lookup CredentialLookup) (*Credential, error) {
	var r loginJSON
	if err := json.Unmarshal(response, &r); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformed, err)
	}
	if err := r.check(); err != nil {
		return nil, err
	}
	s, err := rp.session(ctx, r.Response.ClientDataJSON, Login)
	if err != nil {
		return nil, err
	}
	if len(s.AllowedCredentials) > 0 && !slices.ContainsFunc(s.AllowedCredentials, func(id []byte) bool { return bytes.Equal(id, r.RawID) }) {
		return nil, ErrUnknownCredential
	}
	handle := []byte(r.Response.UserHandle)
	if len(s.UserID) == 0 && len(handle) == 0 {
		return nil, fmt.Errorf("%w: discoverable login without a user handle", ErrUserMismatch)
	}
	if len(s.UserID) > 0 && len(handle) > 0 && !bytes.Equal(handle, s.UserID) {
		return nil, ErrUserMismatch
	}
	stored, err := lookup(ctx, r.RawID, handle)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnknownCredential, err)
	}
	if stored == nil || !bytes.Equal(stored.ID, r.RawID) {
		return nil, ErrUnknownCredential
	}
	owner := s.UserID
	if len(owner) == 0 {
		owner = handle
	}
	if !bytes.Equal(stored.UserID, owner) {
		return nil, ErrUserMismatch
	}

	a, err := parseAuthData(r.Response.AuthenticatorData, false)
	if err != nil {
		return nil, err
	}
	if err := rp.checkFlags(a, s); err != nil {
		return nil, err
	}
	if (a.flags&flagBE != 0) != stored.BackupEligible {
		return nil, fmt.Errorf("%w: backup eligibility changed", ErrMalformed)
	}
	key, err := ParsePublicKey(stored.PublicKey)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(r.Response.ClientDataJSON)
	signed := append(slices.Clone([]byte(r.Response.AuthenticatorData)), digest[:]...)
	if !key.Verify(signed, r.Response.Signature) {
		return nil, ErrSignature
	}
	if (stored.SignCount > 0 || a.signCount > 0) && a.signCount <= stored.SignCount {
		return nil, fmt.Errorf("%w: stored %d, received %d", ErrCloneDetected, stored.SignCount, a.signCount)
	}

	out := *stored
	out.SignCount = a.signCount
	out.BackupState = a.flags&flagBS != 0
	out.UserVerified = a.flags&flagUV != 0
	return &out, nil
}
