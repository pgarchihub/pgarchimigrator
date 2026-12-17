package upgrade

import (
	"strings"
	"testing"
)

func TestChooseTools(t *testing.T) {
	all := []pgTools{{major: 18}, {major: 16}, {major: 17}, {major: 14}}
	for _, tc := range []struct {
		tools          []pgTools
		source, target int
		want           int // 0: none fits
	}{
		{all, 14, 17, 17},
		{all, 14, 18, 18},
		{all, 14, 15, 14}, // older than the target, still reads the source
		{all, 15, 15, 16}, // newer, but the target understands it
		{[]pgTools{{major: 18}}, 14, 17, 18},
		{[]pgTools{{major: 18}}, 14, 16, 0}, // writes a setting 16 does not know
		{[]pgTools{{major: 14}}, 16, 18, 0}, // cannot read the source
		{nil, 14, 18, 0},
	} {
		got, err := chooseTools(tc.tools, tc.source, tc.target)
		if got.major != tc.want || (err == nil) != (tc.want != 0) {
			t.Errorf("%v from %d to %d: got %d, %v", tc.tools, tc.source, tc.target, got.major, err)
		}
	}
}

func TestSplitPassword(t *testing.T) {
	for dsn, want := range map[string]string{
		"postgresql://u:s%40cret@h:5433/db?sslmode=disable&pool_max_conns=4": "postgresql://u@h:5433/db?sslmode=disable",
		`host=h user=u password='s@cret' dbname='my db' pool_max_conns=4`:    `host=h user=u dbname='my db'`,
		"host=h password=s@cret user=u":                                      "host=h user=u",
	} {
		conn, password, err := splitPassword(dsn)
		if err != nil || conn != want || password != "s@cret" {
			t.Errorf("%s: got %q, %q, %v", dsn, conn, password, err)
		}
	}
	if _, _, err := splitPassword("postgresql://u:hidden@h:bad port/db"); err == nil || strings.Contains(err.Error(), "hidden") {
		t.Errorf("an unreadable connection string must fail without showing it: %v", err)
	}
}

func TestSettingValue(t *testing.T) {
	for _, tc := range [][3]string{
		{"search_path", `shop, "$user", "odd"", name"`, `'shop', '$user', 'odd", name'`},
		{"search_path", `""`, `''`},
		{"statement_timeout", "5s", "'5s'"},
		{"app.motto", "it's, fine", "'it''s, fine'"},
	} {
		if got := settingValue(tc[0], tc[1]); got != tc[2] {
			t.Errorf("%s = %s: got %s, want %s", tc[0], tc[1], got, tc[2])
		}
	}
}

func TestParseEntries(t *testing.T) {
	entries := parseEntries("; Archive created at 2026-12-17\r\n;\r\n6; 2615 2200 SCHEMA - public app\r\n215; 1259 16386 TABLE shop orders app\r\n")
	if len(entries) != 2 || !entries[0].isSchemaIn([]string{"public"}) || entries[0].isSchemaIn([]string{"pub"}) {
		t.Fatalf("got %+v", entries)
	}
	if e := entries[1]; e.class != relationClass || e.object != 16386 || e.line != "215; 1259 16386 TABLE shop orders app" {
		t.Errorf("got %+v", e)
	}
}
