package sandbox

// Linux-only rule builders are plain Go so they can be tested on any host.
var (
	LandlockStatus        = landlockStatus
	LandlockWritablePaths = landlockWritablePaths
)

var OwnUnixSockets = ownUnixSockets
