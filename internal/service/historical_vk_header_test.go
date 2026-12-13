package service

import (
	"strings"
	"testing"
)

func TestHistoricalVKHeaderComparison(t *testing.T) {
	for _, tc := range []struct {
		name, header, published, original string
		want                              bool
	}{
		{"author", "Alice (@alice)", "Alice ([id123|@alice])\nText", "Text", true},
		{"reply", "Alice (@alice) → Bob (@bob)", "Alice ([id123|@alice]) → Bob ([id456|@bob])", "", true},
		{"recipient only", "→ Group (@group)", "→ Group ([club123|@group])", "", true},
		{"quoted body", "Alice (@alice)", "Alice ([id123|@alice])\nText", "Alice (@alice)\nText", false},
		{"header plus quoted body", "Alice (@alice)", "Alice ([id123|@alice])\nAlice (@alice)\nText", "Alice (@alice)\nText", true},
		{"different mention", "Alice (@alice)", "Alice ([id123|@other])", "", false},
		{"already corrected", "Alice (@alice)", "Alice (alice)", "", false},
		{"literal legacy", "Alice (@alice)", "Alice (@alice)\nText", "Text", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := repeatedLeadingHeader(strings.Split(tc.published, "\n"), tc.header) >
				repeatedLeadingHeader(strings.Split(tc.original, "\n"), tc.header)

			if got != tc.want {
				t.Fatalf("got %t, want %t", got, tc.want)
			}
		})
	}
}
