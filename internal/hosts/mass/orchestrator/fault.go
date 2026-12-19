package orchestrator

// RuntimeFault identifies the operation that stopped the run executor.
type RuntimeFault struct {
	Component string
	Stage     string
	RunID     string
	SessionID string
	Err       error
}

func (f *RuntimeFault) Error() string {
	return f.Component + "." + f.Stage + ": " + f.Err.Error()
}

func (f *RuntimeFault) Unwrap() error { return f.Err }
