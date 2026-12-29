// Command screenlog-release builds and signs the update manifest of a release.
//
//	screenlog-release manifest -version 1.2.3 -base-url URL -out DIR \
//	    darwin-universal=ScreenLog.zip windows-amd64=ScreenLog-windows.zip
//
// The base64 Ed25519 seed is read from SCREENLOG_UPDATE_PRIVATE_KEY. It must
// match the public key compiled into the app (or -public-key, for tests).
package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"

	"screenlog-client/internal/update"
)

func main() {
	log.SetFlags(0)
	if len(os.Args) < 2 {
		log.Fatal("usage: screenlog-release <manifest|keygen> [flags]")
	}
	var err error
	switch os.Args[1] {
	case "manifest":
		err = manifest(os.Args[2:])
	case "keygen":
		err = keygen(os.Args[2:])
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		log.Fatal(err)
	}
}

// keygen writes a throwaway key pair for update tests.
func keygen(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: screenlog-release keygen DIR")
	}
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return err
	}
	for name, raw := range map[string][]byte{"update.key": priv.Seed(), "update.pub": pub} {
		if err := os.WriteFile(filepath.Join(args[0], name), []byte(base64.StdEncoding.EncodeToString(raw)), 0o600); err != nil {
			return err
		}
	}
	return nil
}

func manifest(args []string) error {
	fs := flag.NewFlagSet("manifest", flag.ExitOnError)
	version := fs.String("version", "", "release version, MAJOR.MINOR.PATCH")
	baseURL := fs.String("base-url", "", "URL prefix of the packages (empty: relative to the manifest)")
	out := fs.String("out", ".", "output directory")
	publicKey := fs.String("public-key", update.ReleasePublicKey(), "public key the signature must verify with")
	_ = fs.Parse(args)

	seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(os.Getenv("SCREENLOG_UPDATE_PRIVATE_KEY")))
	if err != nil || len(seed) != ed25519.SeedSize {
		return errors.New("SCREENLOG_UPDATE_PRIVATE_KEY is missing or not a base64 Ed25519 seed")
	}
	if fs.NArg() == 0 {
		return errors.New("no packages given (platform=path)")
	}
	m := update.Manifest{App: update.AppID, Version: *version, Assets: map[string]update.Asset{}}
	for _, arg := range fs.Args() {
		platform, path, ok := strings.Cut(arg, "=")
		if !ok || (platform != update.PlatformDarwin && platform != update.PlatformWindows) {
			return fmt.Errorf("bad package argument %q", arg)
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		h := sha256.New()
		n, err := io.Copy(h, f)
		f.Close()
		if err != nil {
			return err
		}
		url := filepath.Base(path)
		if *baseURL != "" {
			url = strings.TrimRight(*baseURL, "/") + "/" + url
		}
		m.Assets[platform] = update.Asset{URL: url, SHA256: hex.EncodeToString(h.Sum(nil)), Size: n}
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	sig := update.Sign(ed25519.NewKeyFromSeed(seed), data)
	// Fail here rather than ship a release no installed app would accept.
	if _, err := update.ParseManifest(data, []byte(sig), *publicKey); err != nil {
		return fmt.Errorf("self-check failed (wrong signing key?): %w", err)
	}
	if err := os.WriteFile(filepath.Join(*out, update.ManifestName), data, 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(*out, update.SignatureName), []byte(sig+"\n"), 0o644)
}
