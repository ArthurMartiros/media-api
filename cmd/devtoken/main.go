// Command devtoken creates LOCAL DEVELOPMENT key material and access tokens.
//
//	devtoken keys [-dir .local] [-force]
//	    Writes:
//	      jwt-dev-private.pem          signs dev JWTs (never used by the API)
//	      jwks.json                    JWKS for JWT_JWKS_FILE (APP_ENV=local only)
//	      cloudfront-dev-private.pem   throwaway CloudFront signing key (PKCS#8)
//	      cloudfront-dev-public.pem    its public key (for signature verification)
//
//	devtoken mint -sub user-alice [-dir .local] [-iss ...] [-aud ...] [-ttl 15m]
//	    Prints a signed RS256 access token.
//
// The keys produced here are not trusted by any real CloudFront
// distribution or identity provider. Never use production keys with this
// tool and never commit the generated files (.local/ is git-ignored).
package main

import (
	"context"
	"crypto/rsa"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"media-api/internal/devauth"
	"media-api/internal/security"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "keys":
		err = keys(os.Args[2:])
	case "mint":
		err = mint(os.Args[2:])
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "devtoken:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: devtoken keys [-dir DIR] [-force] | devtoken mint -sub SUBJECT [-dir DIR] [-iss ISS] [-aud AUD] [-ttl DURATION] [-email EMAIL]")
}

func keys(args []string) error {
	fs := flag.NewFlagSet("keys", flag.ExitOnError)
	dir := fs.String("dir", ".local", "output directory")
	force := fs.Bool("force", false, "overwrite existing files")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := os.MkdirAll(*dir, 0o700); err != nil {
		return err
	}

	jwtKey, err := devauth.GenerateRSAKey(2048)
	if err != nil {
		return err
	}
	cfKey, err := devauth.GenerateRSAKey(2048)
	if err != nil {
		return err
	}
	jwks, err := devauth.JWKSJSON("RS256", &jwtKey.PublicKey)
	if err != nil {
		return err
	}
	cfPriv, err := devauth.EncodePKCS8PEM(cfKey)
	if err != nil {
		return err
	}
	cfPub, err := devauth.EncodePublicPEM(&cfKey.PublicKey)
	if err != nil {
		return err
	}

	files := []struct {
		name string
		data []byte
		mode os.FileMode
	}{
		{"jwt-dev-private.pem", devauth.EncodePKCS1PEM(jwtKey), 0o600},
		{"jwks.json", jwks, 0o644},
		// 0644 so the non-root container user can read the bind-mounted
		// file; it is a throwaway development key.
		{"cloudfront-dev-private.pem", cfPriv, 0o644},
		{"cloudfront-dev-public.pem", cfPub, 0o644},
	}
	for _, f := range files {
		p := filepath.Join(*dir, f.name)
		if _, err := os.Stat(p); err == nil && !*force {
			return fmt.Errorf("%s already exists (use -force to overwrite)", p)
		}
	}
	for _, f := range files {
		p := filepath.Join(*dir, f.name)
		if err := os.WriteFile(p, f.data, f.mode); err != nil {
			return err
		}
		if err := os.Chmod(p, f.mode); err != nil {
			return err
		}
		fmt.Println("wrote", p)
	}
	fmt.Println("JWT key ID:", devauth.KeyID(&jwtKey.PublicKey))
	return nil
}

func mint(args []string) error {
	fs := flag.NewFlagSet("mint", flag.ExitOnError)
	dir := fs.String("dir", ".local", "directory containing jwt-dev-private.pem")
	sub := fs.String("sub", "", "subject (user ID), e.g. user-alice")
	iss := fs.String("iss", envOr("JWT_ISSUER", "https://dev-idp.local/"), "issuer")
	aud := fs.String("aud", envOr("JWT_AUDIENCE", "media-api"), "audience")
	email := fs.String("email", "", "optional email claim")
	ttl := fs.Duration("ttl", 15*time.Minute, "token lifetime")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *sub == "" {
		return errors.New("-sub is required")
	}
	key, err := loadKey(filepath.Join(*dir, "jwt-dev-private.pem"))
	if err != nil {
		return err
	}
	tok, err := devauth.MintToken(key, devauth.TokenParams{Issuer: *iss, Audience: *aud, Subject: *sub, Email: *email, TTL: *ttl})
	if err != nil {
		return err
	}
	fmt.Println(tok)
	return nil
}

func loadKey(path string) (*rsa.PrivateKey, error) {
	return security.FileKeyProvider{Path: path}.PrivateKey(context.Background())
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
