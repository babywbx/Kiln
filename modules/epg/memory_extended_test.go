//go:build extended

package epg_test

import "testing"

func TestRefreshKeepsLiveHeapIndependentOfLargeGuideSize(t *testing.T) {
	assertRefreshKeepsLiveHeapIndependentOfGuideSize(t, 240, 200)
}
