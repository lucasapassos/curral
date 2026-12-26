package auth

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lucasapassos/curral/internal/config"
)

func TestAuthenticate(t *testing.T) {
	h, err := Hash("pw")
	if err != nil {
		t.Fatal(err)
	}
	a := New(&config.Users{Users: []config.User{{Name: "u", PasswordHash: h, Roles: []string{"r"}}}}, time.Minute)

	if p := a.Authenticate("u", "pw"); p == nil || p.Roles[0] != "r" {
		t.Fatalf("valid credentials rejected: %v", p)
	}
	start := time.Now()
	if a.Authenticate("u", "pw") == nil || time.Since(start) > 5*time.Millisecond {
		t.Fatal("second check should hit the cache")
	}
	if a.Authenticate("u", "wrong") != nil || a.Authenticate("ghost", "pw") != nil || a.Authenticate("", "") != nil {
		t.Fatal("invalid credentials accepted")
	}
}

func TestAuthenticateCacheSweep(t *testing.T) {
	h, err := Hash("pw")
	if err != nil {
		t.Fatal(err)
	}
	a := New(&config.Users{Users: []config.User{{Name: "u", PasswordHash: h, Roles: []string{"r"}}}}, 20*time.Millisecond)
	if a.Authenticate("u", "pw") == nil || len(a.cache) != 1 {
		t.Fatalf("cache count = %d", len(a.cache))
	}
	time.Sleep(40 * time.Millisecond)
	a.Sweep()
	if len(a.cache) != 0 {
		t.Fatalf("expired entry not swept: count = %d", len(a.cache))
	}
}

func TestAuthenticateCachesOneVerificationPerUser(t *testing.T) {
	password := strings.Repeat("p", 72)
	h, err := Hash(password)
	if err != nil {
		t.Fatal(err)
	}
	a := New(&config.Users{Users: []config.User{{Name: "u", PasswordHash: h}}}, time.Minute)
	if a.Authenticate("u", password) == nil || a.Authenticate("u", password+"suffix") == nil {
		t.Fatal("bcrypt-compatible credentials were rejected")
	}
	if len(a.cache) != 1 {
		t.Fatalf("cache count = %d, want one entry for the user", len(a.cache))
	}
	if a.Authenticate("u", "wrong") != nil {
		t.Fatal("cached verification accepted an incorrect password")
	}
}

func TestAPIKeys(t *testing.T) {
	key, hash, err := NewAPIKey()
	if err != nil || !strings.HasPrefix(key, APIKeyPrefix) || len(hash) != 64 {
		t.Fatalf("%q %q %v", key, hash, err)
	}
	oldKey, oldHash, _ := NewAPIKey()
	a := New(&config.Users{APIKeys: []config.APIKey{
		{Name: "etl-job", KeyHash: strings.ToUpper(hash), Roles: []string{"etl"}},
		{Name: "old-job", KeyHash: oldHash, Expires: "2020-01-01"},
	}}, time.Minute)
	if p := a.AuthenticateAPIKey(key); p == nil || p.Name != "etl-job" || p.Method != MethodAPIKey || p.Roles[0] != "etl" {
		t.Fatalf("valid key: %+v", p)
	}
	for name, k := range map[string]string{
		"expired": oldKey, "unknown": APIKeyPrefix + "AAAA", "no prefix": strings.TrimPrefix(key, APIKeyPrefix), "empty": "",
	} {
		if a.AuthenticateAPIKey(k) != nil {
			t.Errorf("%s key accepted", name)
		}
	}
}

func TestMapIdentity(t *testing.T) {
	a := New(&config.Users{Identities: []config.Identity{
		{Match: "ana@gmail.com", Roles: []string{"analyst"}},
		{Match: "*@corp.com", Roles: []string{"analyst", "etl"}},
	}}, 0)
	in := &Principal{Name: "ana@gmail.com", Roles: []string{"from-token"}, Method: MethodJWT}
	out := a.MapIdentity(in)
	if strings.Join(out.Roles, ",") != "from-token,analyst" || len(in.Roles) != 1 {
		t.Fatalf("out=%v in=%v", out.Roles, in.Roles)
	}
	if got := a.MapIdentity(&Principal{Name: "bob@corp.com", Roles: []string{"analyst"}}).Roles; strings.Join(got, ",") != "analyst,etl" {
		t.Fatalf("dedupe: %v", got)
	}
	if got := a.MapIdentity(&Principal{Name: "eve@gmail.com"}).Roles; len(got) != 0 {
		t.Fatalf("unmapped user got roles %v", got)
	}
}

func TestPasswordCheckUsesContextAndRechecksAdmission(t *testing.T) {
	a := New(&config.Users{}, 0)
	a.bcryptSlots = make(chan struct{}, 1)
	a.bcryptSlots <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if p, checked := a.AuthenticateContext(ctx, "u", "guess", nil); p != nil || checked {
		t.Fatal("canceled request verified a password")
	}
	<-a.bcryptSlots
	if p, checked := a.AuthenticateContext(context.Background(), "u", "guess", func() bool {
		if len(a.bcryptSlots) != 1 {
			t.Error("recheck ran without a bcrypt slot")
		}
		return false
	}); p != nil || checked {
		t.Fatal("authentication proceeded after admission was revoked")
	}
}
