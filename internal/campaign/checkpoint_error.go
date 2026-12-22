package campaign

import "fmt"

// FinalCheckpointError reports that a campaign finished evaluating but could
// not save its final checkpoint generation. The Report returned next to it is
// complete, so callers can still render the result; they must not treat the
// run as successful, because --report-only and later runs cannot see it.
type FinalCheckpointError struct {
	Path string
	Err  error
}

func (e *FinalCheckpointError) Error() string {
	return fmt.Sprintf("save final checkpoint %s: %v", e.Path, e.Err)
}

func (e *FinalCheckpointError) Unwrap() error { return e.Err }
