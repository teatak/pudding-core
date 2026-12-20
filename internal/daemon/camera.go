package daemon

import (
	"bytes"
	"context"
	"image/jpeg"
	"time"

	"github.com/teatak/pudding-core/internal/browser"
	"github.com/teatak/pudding-core/internal/desktopcamera"
	"github.com/teatak/pudding-core/internal/engine"
)

type electronCamera struct {
	bridge *browser.ElectronBridgeService
}

func (c electronCamera) CapturePhoto(ctx context.Context) (*desktopcamera.Photo, error) {
	if !engine.IsDesktopRequest(ctx) {
		return nil, desktopcamera.NewError(desktopcamera.CodePermissionDenied, "camera requires a local desktop request")
	}
	ctx, cancel := context.WithTimeout(ctx, desktopcamera.DefaultTimeout)
	defer cancel()
	data, code, err := c.bridge.CameraPhoto(ctx)
	if err != nil {
		return nil, err
	}
	switch code {
	case desktopcamera.CodePermissionDenied, desktopcamera.CodeUnavailable, desktopcamera.CodeTimeout:
		return nil, desktopcamera.NewError(code, "")
	case "":
	default:
		return nil, desktopcamera.NewError(desktopcamera.CodeFailed, "")
	}
	if _, err := jpeg.DecodeConfig(bytes.NewReader(data)); err != nil {
		return nil, desktopcamera.NewError(desktopcamera.CodeFailed, "camera returned an invalid JPEG")
	}
	return &desktopcamera.Photo{Data: data, MIME: "image/jpeg", Name: desktopcamera.Filename(time.Now())}, nil
}
