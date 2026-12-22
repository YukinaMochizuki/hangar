package computeapi

// Reasons the node gives for MachineReady while a container machine's
// guest holds its process back for want of its Secrets' values, which it
// is given at each boot (docs/decisions/workload-secrets.md).
const (
	// ReasonWaitingForSecrets is a guest that waits for its node to give
	// it its Secrets' values: asking the apiserver, or the guest.
	ReasonWaitingForSecrets = "WaitingForSecrets"
	// ReasonSecretNotFound is a Secret the container names that does not
	// exist, is not of type opaque, or does not open; the message names
	// it. The node asks again, less often each time, and the container
	// starts by itself once it is there.
	ReasonSecretNotFound = "SecretNotFound"
	// ReasonSecretKeyNotFound is a key the container reads that its Secret
	// does not hold; the message names both.
	ReasonSecretKeyNotFound = "SecretKeyNotFound"
	// ReasonGuestTooOld is a guest whose hangar-init, from before secrets,
	// cannot be given them: the node stops it, so its process does not run
	// without them, and it boots again on the node's own.
	ReasonGuestTooOld = "GuestTooOld"
)
