package format

// UserTag builds the per-inbound user identifier ("<tag>|<uuid>") used as the
// Xray user email. Plain concatenation avoids fmt's reflection and allocations.
func UserTag(tag string, uuid string) string {
	return tag + "|" + uuid
}
