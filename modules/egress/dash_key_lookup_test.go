package egress

import (
	"context"
	"errors"
	"testing"

	"github.com/babywbx/kiln/modules/config"
)

func TestLookupManifestKeyFindsTheFirstResolvableKID(t *testing.T) {
	t.Parallel()
	body := `<MPD><ContentProtection cenc:default_KID="11111111-1111-1111-1111-111111111111"/>` +
		`<ContentProtection cenc:default_KID="22222222-2222-2222-2222-222222222222"/></MPD>`
	var calls int
	lookup := func(_ context.Context, kids []string, _ []byte, _ string) ([]config.KeyPair, error) {
		calls++
		if kids[0] == "11111111111111111111111111111111" {
			return nil, errors.New("not available")
		}
		return []config.KeyPair{{KID: kids[0], Key: "00112233445566778899aabbccddeeff"}}, nil
	}
	pairs := lookupManifestKey(context.Background(), lookup, body, "https://origin.example.com/live.mpd")
	if len(pairs) != 1 || calls != 2 {
		t.Fatalf("pairs=%v calls=%d", pairs, calls)
	}
	key, exact, err := selectKey(pairs, body)
	if err != nil || !exact || key != "00112233445566778899aabbccddeeff" {
		t.Fatalf("selectKey = %q, %v, %v", key, exact, err)
	}
	if _, _, err := selectKey(nil, body); err == nil {
		t.Fatal("encrypted manifest without keys must fail")
	}
}

func TestSelectKeyKeepsTheFirstKeyFallback(t *testing.T) {
	t.Parallel()
	keys := []config.KeyPair{{KID: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Key: "0123456789abcdef0123456789abcdef"}}
	cases := map[string]string{
		"unmatched kid":          `<MPD><ContentProtection cenc:default_KID="aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"/></MPD>`,
		"protection without kid": `<MPD><ContentProtection schemeIdUri="urn:mpeg:dash:mp4protection:2011" value="cenc"/></MPD>`,
		"no protection":          `<MPD></MPD>`,
	}
	for name, body := range cases {
		key, exact, err := selectKey(keys, body)
		if err != nil || exact || key != keys[0].Key {
			t.Errorf("%s: selectKey = %q, %v, %v; want the first key", name, key, exact, err)
		}
	}
	if key, _, err := selectKey(nil, `<MPD></MPD>`); err != nil || key != "" {
		t.Errorf("clear manifest without keys: %q, %v", key, err)
	}
}
