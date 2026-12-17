package ui

import "testing"

// Every value checked against zfs_nicebytes of libzfs 2.4.5.
func TestBytes(t *testing.T) {
	for n, want := range map[uint64]string{
		0:                    "0B",
		1:                    "1B",
		512:                  "512B",
		1023:                 "1023B",
		1024:                 "1K",
		1025:                 "1.00K",
		1152:                 "1.12K", // a tie rounds to even, as printf does
		1536:                 "1.50K",
		10239:                "10.0K",
		10240:                "10K",
		102400:               "100K",
		104857:               "102K",
		1047552:              "1023K",
		1048575:              "1024K",
		1048576:              "1M",
		1258291:              "1.20M",
		16777216:             "16M",
		529530880:            "505M",
		1288490188:           "1.20G",
		12884901888:          "12G",
		13314398618:          "12.4G",
		1099511627776:        "1T",
		5629499534213:        "5.12T",
		1152921504606846975:  "1024P",
		1152921504606846976:  "1E",
		18446744073709551615: "16.0E",
	} {
		if got := Bytes(n); got != want {
			t.Errorf("Bytes(%d) = %q, want %q", n, got, want)
		}
	}
}

// Values as `zfs get special_small_blocks,recordsize` prints them
// (OpenZFS 2.4.5, 2026-12-16).
func TestProp(t *testing.T) {
	for n, want := range map[uint64]string{0: "0", 512: "512", 4096: "4K", 128 << 10: "128K", 1 << 20: "1M"} {
		if got := Prop(n); got != want {
			t.Errorf("Prop(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestFill(t *testing.T) {
	for _, c := range []struct {
		used, size uint64
		want       string
	}{
		{101 << 20, 2980 << 20, "101M of 2.91G (3%)"},
		{800 << 20, 7936 << 20, "800M of 7.75G (10%)"},
		{3 << 30, 2 << 30, "3G of 2G (150%)"},
		{0, 0, "-"},
	} {
		if got := Fill(c.used, c.size); got != c.want {
			t.Errorf("Fill(%d, %d) = %q, want %q", c.used, c.size, got, c.want)
		}
	}
}
