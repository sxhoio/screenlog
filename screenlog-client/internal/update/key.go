package update

// releasePublicKey verifies update manifests. The matching private key is only
// held by the release pipeline.
const releasePublicKey = "IT5TjsiQuAeu0ZKvGieIsbjj3os93JFtnqxPbz+0ktg="

// ReleasePublicKey is the key release builds trust.
func ReleasePublicKey() string { return releasePublicKey }
