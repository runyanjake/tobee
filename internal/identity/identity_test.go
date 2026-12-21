package identity

import (
	"reflect"
	"testing"
)

func TestLinkedAccountsShareAPerson(t *testing.T) {
	d, err := Load([]string{"IDENTITY_JAKE=discord:264301820258680834, email:Jake@Example.com", "OTHER=1"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"jake": {"discord:264301820258680834", "email:jake@example.com"}}
	if got := d.People(); !reflect.DeepEqual(got, want) {
		t.Fatalf("People() = %v, want %v", got, want)
	}
}

func TestAccountClaimedTwiceIsRejected(t *testing.T) {
	if _, err := Load([]string{"IDENTITY_A=discord:1", "IDENTITY_B=discord:1"}); err == nil {
		t.Fatal("shared account accepted")
	}
}
