package delegation

import (
	"strings"
	"testing"
)

// The authorization store appends records oldest first, keeps the user's
// words byte for byte, removes by a well-formed sa- id, and refuses fields
// outside their rune bounds without cutting them.
func TestStandingAuthorizationStoreAddListAndRemove(t *testing.T) {
	dir := t.TempDir()
	if all, err := StandingAuthorizationsOf(dir); err != nil || len(all) != 0 {
		t.Fatalf("empty store: %+v, err %v", all, err)
	}

	words := "  原话第一行\n原话第二行  "
	first, err := AddStandingAuthorization(dir, "这批收官", words)
	if err != nil || !ValidStandingAuthorizationID(first.ID) || first.Scope != "这批收官" || first.UserSaid != words || first.At.IsZero() {
		t.Fatalf("first = %+v, err %v", first, err)
	}
	second, err := AddStandingAuthorization(dir, "下一轮", "继续")
	if err != nil || second.ID == first.ID {
		t.Fatalf("second = %+v, err %v", second, err)
	}
	all, err := StandingAuthorizationsOf(dir)
	if err != nil || len(all) != 2 || all[0].ID != first.ID || all[0].UserSaid != words || all[1].ID != second.ID {
		t.Fatalf("list = %+v, err %v", all, err)
	}

	for _, tc := range []struct{ scope, words string }{
		{"", "继续"},
		{" \n\t", "继续"},
		{"范围", ""},
		{"范围", " \n\t"},
		{strings.Repeat("范", MaxStandingAuthorizationScopeRunes+1), "继续"},
		{"范围", strings.Repeat("原", MaxStandingAuthorizationUserSaidRunes+1)},
	} {
		if _, err := AddStandingAuthorization(dir, tc.scope, tc.words); err == nil {
			t.Fatalf("scope %d runes, words %d runes was accepted", len([]rune(tc.scope)), len([]rune(tc.words)))
		}
	}
	if all, err = StandingAuthorizationsOf(dir); err != nil || len(all) != 2 {
		t.Fatalf("a refusal changed the store: %+v, err %v", all, err)
	}

	fullScope := strings.Repeat("范", MaxStandingAuthorizationScopeRunes)
	fullWords := strings.Repeat("原", MaxStandingAuthorizationUserSaidRunes)
	full, err := AddStandingAuthorization(dir, fullScope, fullWords)
	if err != nil || full.Scope != fullScope || full.UserSaid != fullWords {
		t.Fatalf("at the limits: %+v, err %v", full, err)
	}

	if _, err := RemoveStandingAuthorization(dir, "sa-ABC"); err == nil {
		t.Fatal("a malformed id was accepted")
	}
	if found, err := RemoveStandingAuthorization(dir, "sa-zzzzzz"); err != nil || found {
		t.Fatalf("missing id: found %v, err %v", found, err)
	}
	if found, err := RemoveStandingAuthorization(dir, first.ID); err != nil || !found {
		t.Fatalf("remove: found %v, err %v", found, err)
	}
	all, err = StandingAuthorizationsOf(dir)
	if err != nil || len(all) != 2 || all[0].ID != second.ID || all[1].ID != full.ID {
		t.Fatalf("after remove: %+v, err %v", all, err)
	}
}
