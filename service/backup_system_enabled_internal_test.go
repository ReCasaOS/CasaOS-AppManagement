package service

import "testing"

func TestEnabledWordLeavesEverythingButDisabled(t *testing.T) {
	for word, want := range map[string]bool{
		"disabled": false,
		"enabled":  true, "enabled-runtime": true, "masked": true, "masked-runtime": true,
		"static": true, "alias": true, "indirect": true, "generated": true, "transient": true,
		"linked": true, "linked-runtime": true, "not-found": true, "": true,
	} {
		if got := enabledWord(word); got != want {
			t.Errorf("enabledWord(%q) = %v, want %v", word, got, want)
		}
	}
}
