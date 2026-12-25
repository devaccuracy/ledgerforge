package domain

import "testing"

func TestAmountDisplay(t *testing.T) {
	for _, tt := range []struct {
		amount int64
		scale  int
		want   string
	}{
		{3000000, 2, "30,000.00 X"}, {0, 2, "0.00 X"}, {5, 2, "0.05 X"}, {-5, 2, "-0.05 X"}, {-123456, 2, "-1,234.56 X"},
		{999, 0, "999 X"}, {1000, 0, "1,000 X"}, {1, 18, "0.000000000000000001 X"},
	} {
		if got := NewAmount(tt.amount).Display(tt.scale, "X"); got != tt.want {
			t.Errorf("%d at scale %d: got %q, want %q", tt.amount, tt.scale, got, tt.want)
		}
	}
}
