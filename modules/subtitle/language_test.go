package subtitle

import "testing"

func TestNormalizeLanguage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		raw  string
		want Language
	}{
		{raw: "zh", want: Language{Tag: "zh-Hant", Name: "繁體中文"}},
		{raw: " ZH ", want: Language{Tag: "zh-Hant", Name: "繁體中文"}},
		{raw: "chs", want: Language{Tag: "zh-Hans", Name: "简体中文"}},
		{raw: "zh-CN", want: Language{Tag: "zh-Hans", Name: "简体中文"}},
		{raw: "zh-HK", want: Language{Tag: "zh-Hant", Name: "繁體中文"}},
		{raw: "en", want: Language{Tag: "en", Name: "English"}},
		{raw: "eng", want: Language{Tag: "en", Name: "English"}},
		{raw: "fr-CA", want: Language{Tag: "fr-CA", Name: "fr-CA"}},
		{raw: "", want: Language{Tag: "und", Name: "Unknown"}},
	}

	for _, tc := range tests {
		t.Run(tc.raw, func(t *testing.T) {
			t.Parallel()
			if got := NormalizeLanguage(tc.raw); got != tc.want {
				t.Fatalf("NormalizeLanguage(%q) = %#v, want %#v", tc.raw, got, tc.want)
			}
		})
	}
}
