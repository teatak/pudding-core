package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/teatak/cart/v3"
	"github.com/teatak/pudding-core/internal/store"
)

func queuedInputResponse(ctx context.Context, input *store.QueuedInput) *store.QueuedInput {
	if input != nil && isRemoteLocalAgent(ctx, input.Provider) {
		// The runtime snapshot contains the desktop account ID and workspace path.
		view := *input
		view.ModelConfig = nil
		return &view
	}
	return input
}

func queuedInputsResponse(ctx context.Context, inputs []*store.QueuedInput) map[string]any {
	for index, input := range inputs {
		inputs[index] = queuedInputResponse(ctx, input)
	}
	return map[string]any{"queuedInputs": inputs}
}

func (s *Server) reorderQueuedInputs(c *cart.Context) error {
	id, _ := c.Param("id")
	var req struct {
		ClientMessageIDs []string `json:"clientMessageIDs"`
	}
	if err := decode(c, &req); err != nil || req.ClientMessageIDs == nil {
		return badRequest(c, "clientMessageIDs is required")
	}
	res, err := s.store.ReorderQueuedInputs(c.Request.Context(), id, req.ClientMessageIDs)
	if errors.Is(err, store.ErrQueueChanged) {
		c.JSON(http.StatusConflict, map[string]string{"error": "queued_inputs_changed"})
		return nil
	}
	if err != nil {
		return s.fail(c, err)
	}
	// Moving an editing head can unblock the next queued input.
	s.engine.TryDrainQueued(id)
	c.JSON(http.StatusOK, queuedInputsResponse(c.Request.Context(), res.Inputs))
	return nil
}
