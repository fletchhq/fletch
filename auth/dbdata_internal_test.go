package auth

import (
	"slices"
	"testing"
	"time"
)

func TestSessionDataCarriesAuthTimeAndAMR(t *testing.T) {
	at := time.Date(2026, 3, 1, 12, 0, 0, 5, time.UTC)
	in := Session{Data: map[string]string{"ua": "curl"}, AuthTime: at, AMR: []string{"pwd", "otp"}}
	raw, err := encodeSessionData(in)
	if err != nil {
		t.Fatal(err)
	}
	if in.Data[authTimeDataKey] != "" {
		t.Fatal("encode changed the caller's Data")
	}
	var out Session
	if err := decodeSessionData(raw, &out); err != nil {
		t.Fatal(err)
	}
	if !out.AuthTime.Equal(at) || !slices.Equal(out.AMR, in.AMR) || len(out.Data) != 1 || out.Data["ua"] != "curl" {
		t.Fatalf("round trip = %+v", out)
	}

	raw, _ = encodeSessionData(Session{AuthTime: at})
	out = Session{}
	if err := decodeSessionData(raw, &out); err != nil || out.Data != nil || !out.AuthTime.Equal(at) {
		t.Fatalf("auth time only: %+v %v", out, err)
	}
	if raw, _ := encodeSessionData(Session{}); raw.Valid {
		t.Fatal("empty session stored data")
	}
}
