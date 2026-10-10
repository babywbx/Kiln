package mediaurl

import (
	"net/url"
	"testing"
)

func TestResolveRefPreservesRelativeMediaQueryAndFragment(t *testing.T) {
	baseRaw := "https://origin.example/live/index.m3u8?parent=ignored"
	base, err := ParseBase(baseRaw)
	if err != nil {
		t.Fatal(err)
	}
	stdBase, err := url.Parse(baseRaw)
	if err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		ref  string
		want string
	}{
		{name: "segment", ref: "seg.ts?token=segment", want: "https://origin.example/live/seg.ts?token=segment"},
		{name: "key", ref: "keys/key.bin?token=key#rotation", want: "https://origin.example/live/keys/key.bin?token=key#rotation"},
		{name: "map", ref: "/init.mp4?token=map", want: "https://origin.example/init.mp4?token=map"},
		{name: "absolute", ref: "https://cdn.example/x.ts?token=1#frag", want: "https://cdn.example/x.ts?token=1#frag"},
		{name: "dot-parent", ref: "../shared/seg.m4s", want: "https://origin.example/shared/seg.m4s"},
		{name: "protocol-relative", ref: "//cdn.example/live/seg.ts", want: "https://cdn.example/live/seg.ts"},
		{name: "query-only", ref: "?token=next", want: "https://origin.example/live/index.m3u8?token=next"},
		{name: "percent-encoded", ref: "seg%200.ts", want: "https://origin.example/live/seg%200.ts"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := ResolveRef(baseRaw, test.ref)
			if err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("ResolveRef() = %q, want %q", got, test.want)
			}
			gotBase, err := base.Resolve(test.ref)
			if err != nil {
				t.Fatal(err)
			}
			stdRef, err := url.Parse(test.ref)
			if err != nil {
				t.Fatal(err)
			}
			stdWant := stdBase.ResolveReference(stdRef).String()
			if gotBase != stdWant {
				t.Fatalf("Base.Resolve() = %q, want stdlib %q", gotBase, stdWant)
			}
		})
	}
}
