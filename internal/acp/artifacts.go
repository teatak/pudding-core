package acp

import (
	"context"
	"errors"
	"os"

	"github.com/teatak/pudding-core/internal/home"
)

type artifactSessionKey struct{}

// WithArtifactSession binds a Pudding-owned host turn to the session returned by agy.
func WithArtifactSession(ctx context.Context, sessionID string) context.Context {
	return context.WithValue(ctx, artifactSessionKey{}, sessionID)
}

func ArtifactSession(ctx context.Context) string {
	id, _ := ctx.Value(artifactSessionKey{}).(string)
	if !conversationUUID.MatchString(id) {
		return ""
	}
	return id
}

func OpenArtifactRoot(ctx context.Context) (*os.Root, error) {
	id := ArtifactSession(ctx)
	if id == "" {
		return nil, errors.New("an active Antigravity host session is required")
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	return home.OpenExistingArtifactRoot(userHome, ".gemini", "antigravity-cli", "brain", id)
}
