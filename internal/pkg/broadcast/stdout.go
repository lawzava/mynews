package broadcast

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
)

type StdOut struct{}

func NewStdOutClient() *StdOut {
	return &StdOut{}
}

func (s StdOut) Send(ctx context.Context, message Story) error {
	err := ctx.Err()
	if err != nil {
		return fmt.Errorf("broadcasting to stdout: %w", err)
	}

	res, err := json.Marshal(message)
	if err != nil {
		return &PermanentError{Err: fmt.Errorf("marshaling message to JSON failed: %w", err)}
	}

	_, err = fmt.Fprintln(os.Stdout, string(res))
	if err != nil {
		return fmt.Errorf("failed to write message to stdout: %w", err)
	}

	return nil
}

func (s StdOut) Name() string {
	return "stdout"
}
