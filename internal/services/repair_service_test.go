package services

import "testing"

func TestRepairDiffTypes(t *testing.T) {
	missing := repairDiffTypes(false)
	if len(missing) != 1 || missing[0] != "missing_target" {
		t.Fatalf("%v", missing)
	}
	both := repairDiffTypes(true)
	if len(both) != 2 || both[0] != "missing_target" || both[1] != "mismatch" {
		t.Fatalf("%v", both)
	}
}

func TestParseRepairTime(t *testing.T) {
	parsed, err := ParseRepairTime("2026-12-15 13:13:50")
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Hour() != 13 || parsed.Minute() != 13 || parsed.Second() != 50 {
		t.Fatalf("%s", parsed)
	}
	if _, err := ParseRepairTime("not-a-time"); err == nil {
		t.Fatal("非法时间应失败")
	}
	rfc, err := ParseRepairTime("2026-12-15T05:13:50Z")
	if err != nil {
		t.Fatal(err)
	}
	if rfc.UTC().Hour() != 5 {
		t.Fatalf("%s", rfc)
	}
}
