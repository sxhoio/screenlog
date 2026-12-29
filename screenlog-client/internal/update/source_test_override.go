//go:build updatetest

package update

import (
	"os"
	"time"
)

// This file only exists in binaries built with -tags updatetest, which the
// release pipeline never publishes. It lets tests point the updater at a local
// feed signed with a throwaway key.
const defaultFeedURL = "https://github.com/sxhoio/screenlog/releases/latest/download/" + ManifestName

func feedSource() (feedURL, publicKey string, requireHTTPS bool) {
	feedURL, publicKey = defaultFeedURL, releasePublicKey
	if v := os.Getenv("SCREENLOG_UPDATE_FEED"); v != "" {
		feedURL = v
	}
	if v := os.Getenv("SCREENLOG_UPDATE_PUBKEY"); v != "" {
		publicKey = v
	}
	return feedURL, publicKey, false
}

// Schedule is the delay before the first check and the interval after it.
func Schedule() (initial, every time.Duration) {
	initial, every = 30*time.Second, 6*time.Hour
	if d, err := time.ParseDuration(os.Getenv("SCREENLOG_UPDATE_DELAY")); err == nil {
		initial = d
	}
	return initial, every
}
