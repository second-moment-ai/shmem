package staleservers

// No ps or signals here, and stdio servers there have no self-swap to
// get stuck.
const canSignal = false

func terminate(int) error { return nil }
