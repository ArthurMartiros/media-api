package security

import (
	"regexp"
	"strings"
)

// MaxMediaIDLength bounds media identifiers.
const MaxMediaIDLength = 64

// mediaIDPattern is a strict allow-list for media identifiers. Media IDs are
// interpolated into CloudFront policy resources and cookie paths, so they must
// never contain wildcard characters ('*', '?'), path separators, dots, percent
// encodings, whitespace or cookie/URL delimiters.
var mediaIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// manifestSegmentPattern restricts each path segment of an HLS manifest path.
var manifestSegmentPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// MaxObjectKeyLength bounds object-storage keys recorded for media sources.
const MaxObjectKeyLength = 1024

// objectKeySegmentPattern restricts each "/"-separated segment of an object
// key. Keys are bucket-relative: no leading slash, no empty segments, no
// wildcard, percent-encoding, whitespace or backslash characters.
var objectKeySegmentPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,254}$`)

// ValidObjectKey reports whether k is a safe, bucket-relative object key
// such as "uploads/vid-123/source.mp4". Dot segments and ".." anywhere are
// rejected so a key can never be read as a path traversal.
func ValidObjectKey(k string) bool {
	if k == "" || len(k) > MaxObjectKeyLength || strings.Contains(k, "..") {
		return false
	}
	for _, seg := range strings.Split(k, "/") {
		if !objectKeySegmentPattern.MatchString(seg) {
			return false
		}
	}
	return true
}

// ValidMediaID reports whether id is an acceptable media identifier.
func ValidMediaID(id string) bool {
	return len(id) <= MaxMediaIDLength && mediaIDPattern.MatchString(id)
}

// ValidManifestPath reports whether p is a safe relative path to an HLS
// master playlist inside a media directory, e.g. "master.m3u8" or
// "hls/master.m3u8".
func ValidManifestPath(p string) bool {
	if p == "" || len(p) > 256 || !strings.HasSuffix(p, ".m3u8") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." || strings.Contains(seg, "..") || !manifestSegmentPattern.MatchString(seg) {
			return false
		}
	}
	return true
}
