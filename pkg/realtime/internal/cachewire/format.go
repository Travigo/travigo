package cachewire

import "unicode/utf8"

const (
	MaxPayloadBytes = 512 << 20 // Default maximum Redis string size.
	maxInitialItems = 1024      // Grow larger collections as their elements are decoded.
)

// Text matches encoding/json's one replacement rune per invalid input byte.
func Text(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	return string([]rune(s))
}
