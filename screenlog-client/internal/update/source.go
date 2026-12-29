//go:build !updatetest

package update

import "time"

// Release builds trust exactly one feed and one key. There is deliberately no
// runtime override.
const defaultFeedURL = "https://github.com/sxhoio/screenlog/releases/latest/download/" + ManifestName

func feedSource() (feedURL, publicKey string, requireHTTPS bool) {
	return defaultFeedURL, releasePublicKey, true
}

// Schedule is the delay before the first check and the interval after it.
func Schedule() (initial, every time.Duration) { return 30 * time.Second, 6 * time.Hour }
