package ui

import "strconv"

// Bytes writes n the way `zfs list` and `zfs get` do (zfs_nicebytes of
// OpenZFS lib/libzutil): binary units B K M G T P E, an exact multiple
// of its unit without decimals ("512B", "16M", "0B"), else the most
// decimals (2, 1, 0) that keep it within 5 characters ("1.20G", "505M",
// "10.0K").
func Bytes(n uint64) string {
	const units = "BKMGTPE"
	i := 0
	for m := n; m >= 1024 && i < len(units)-1; m /= 1024 {
		i++
	}
	u := units[i : i+1]
	if i == 0 || n%(1<<(10*i)) == 0 {
		return strconv.FormatUint(n>>(10*i), 10) + u
	}
	v := float64(n) / float64(uint64(1)<<(10*i))
	var s string
	for prec := 2; prec >= 0; prec-- {
		if s = strconv.FormatFloat(v, 'f', prec, 64) + u; len(s) <= 5 {
			break
		}
	}
	return s
}

// Prop writes a size property (recordsize, special_small_blocks) the way
// `zfs get` does: like Bytes, but without the B of plain bytes ("0",
// "512", "4K").
func Prop(n uint64) string {
	if n < 1024 {
		return strconv.FormatUint(n, 10)
	}
	return Bytes(n)
}

// Fill writes used of size with the percentage: "101M of 2.91G (3%)".
// A size of 0 is "-".
func Fill(used, size uint64) string {
	if size == 0 {
		return "-"
	}
	return Bytes(used) + " of " + Bytes(size) + " (" + strconv.FormatFloat(float64(used)*100/float64(size), 'f', 0, 64) + "%)"
}
