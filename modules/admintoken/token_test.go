package admintoken

import "testing"

func TestTokenShapeAndScopes(t *testing.T) {
	token, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	if !Valid(token) || token[:len(Prefix)] != "kiln_v1_" || len(Hash(token)) != 64 ||
		DisplayPrefix(token) != token[:len(Prefix)+8] {
		t.Fatalf("unexpected token shape")
	}
	if Valid(token[:len(token)-1]) || Valid(token+"a") || Valid("kiln_v2_"+token[len(Prefix):]) || Valid(token[:20]+"_"+token[21:]) {
		t.Fatal("malformed token accepted")
	}
	scopes, err := NormalizeScopes([]string{"refresh", "read", "read"})
	if err != nil || len(scopes) != 2 || scopes[0] != "read" || scopes[1] != "refresh" {
		t.Fatalf("scopes = %v, err = %v", scopes, err)
	}
	if _, err := NormalizeScopes([]string{"owner"}); err == nil {
		t.Fatal("unknown scope accepted")
	}
	encoded, err := EncodeScopes(scopes)
	if err != nil {
		t.Fatal(err)
	}
	decoded, allowed := DecodeAndAllows(encoded, ScopeRead)
	if !allowed || len(decoded) != 2 {
		t.Fatalf("DecodeAndAllows = %v, %v", decoded, allowed)
	}
	if _, allowed := DecodeAndAllows(encoded, ScopeWrite); allowed {
		t.Fatal("unexpected write scope allowed")
	}
	if allocs := testing.AllocsPerRun(100, func() {
		_ = Valid(token)
		_ = Digest(token)
		_, _ = DecodeAndAllows(encoded, ScopeRead)
		_ = DecodeScopes(encoded)
	}); allocs != 0 {
		t.Fatalf("allocs = %v, want 0", allocs)
	}
}
