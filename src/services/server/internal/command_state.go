package internal

const (
	commandQueued        = "queued"
	commandDispatched    = "dispatched"
	commandAccepted      = "accepted"
	commandRunning       = "running"
	commandSucceeded     = "succeeded"
	commandFailed        = "failed"
	commandExpired       = "expired"
	commandResultUnknown = "result_unknown"
)

func commandStateTerminal(state string) bool {
	switch state {
	case commandSucceeded, commandFailed, commandExpired:
		return true
	default:
		return false
	}
}

func commandStateCanExpire(state string) bool {
	return state == commandQueued || state == commandDispatched
}

func validConnectorCommandState(state string) bool {
	switch state {
	case commandDispatched, commandAccepted, commandRunning, commandResultUnknown, commandSucceeded, commandFailed:
		return true
	default:
		return false
	}
}
