package telegram

import (
	"errors"
	"testing"

	"github.com/gotd/td/tgerr"
	"github.com/langhua98/xiaoju-cloud/internal/storage"
)

func TestDeleteError(t *testing.T) {
	if err := deleteError(tgerr.New(403, "MESSAGE_DELETE_FORBIDDEN")); !errors.Is(err, storage.ErrUndeletable) {
		t.Fatalf("forbidden must be ErrUndeletable: %v", err)
	}
	if err := deleteError(errors.New("connection reset")); errors.Is(err, storage.ErrUndeletable) {
		t.Fatalf("network errors must stay retryable: %v", err)
	}
}
