package format

// Decompress reverses Compress. A body of more than limit bytes is refused.
func Decompress(stored []byte, compressed bool, limit int, lim Limits) ([]byte, error) {
	return decompress(stored, compressed, limit, lim.budget())
}
