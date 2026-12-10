package render

import "testing"

func TestNumberFormat(t *testing.T) {
	for _, tc := range []struct{ accept, want string }{
		{"", "£12,345,678.05"},
		{"nonsense;;", "£12,345,678.05"},
		{"en-GB,en;q=0.9", "£12,345,678.05"},
		{"de-DE,de;q=0.9,en;q=0.8", "£12.345.678,05"},
		{"fr-FR", "£12 345 678,05"},
		{"en-IN", "£1,23,45,678.05"},
		{"ar-EG", "£12,345,678.05"},
	} {
		n := numberFormat(tc.accept)
		if got := n.format(1234567805, "£"); got != tc.want {
			t.Errorf("%q: %q, want %q", tc.accept, got, tc.want)
		}
	}

	n := numberFormat("de")
	for minor, want := range map[int64]string{0: "0,00", 7: "0,07", 99999: "999,99", 100000: "1.000,00", -123456: "−1.234,56"} {
		if got := n.format(minor, ""); got != want {
			t.Errorf("%d: %q, want %q", minor, got, want)
		}
	}
	if got := n.reformat(amountRe("£"), "£", "Al added “v1.25” (£1850.00 → £9.50)"); got != "Al added “v1.25” (£1.850,00 → £9,50)" {
		t.Errorf("reformatted: %q", got)
	}
}
