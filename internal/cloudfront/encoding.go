package cloudfront

import (
	"encoding/base64"
	"strings"
)

// CloudFront's URL/cookie-safe Base64 alphabet replaces '+', '=' and '/'
// (which are invalid in query strings) with '-', '_' and '~'. Note this is
// NOT RFC 4648 base64url, which uses '-' and '_' for '+' and '/' and drops
// padding.
var (
	awsEncodeReplacer = strings.NewReplacer("+", "-", "=", "_", "/", "~")
	awsDecodeReplacer = strings.NewReplacer("-", "+", "_", "=", "~", "/")
)

// EncodeBase64 applies standard Base64 followed by CloudFront's character
// substitutions.
func EncodeBase64(b []byte) string {
	return awsEncodeReplacer.Replace(base64.StdEncoding.EncodeToString(b))
}

// DecodeBase64 reverses EncodeBase64.
func DecodeBase64(s string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(awsDecodeReplacer.Replace(s))
}
