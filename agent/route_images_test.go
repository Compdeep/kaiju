package agent

import (
	"context"
	"testing"
)

// A turn with images is routed like any other, and the router is told of them
// by count and file name. Every image turn used to skip the router and go to a
// model with no tools (chat 554d9311, 2026-12-20).
func TestTheRouterIsToldOfImages(t *testing.T) {
	model := newStubModel(t, map[string]stubReply{
		"route": {Args: map[string]any{"mode": "agent"}},
	})
	a := agentOnStub(t, model)
	ctx := WithVisionImages(context.Background(), []string{"data:image/png;base64,AA=="}, "logo.png")
	if mode := a.Route(ctx, "t1", "put this in the email signature", nil); mode != "agent" {
		t.Errorf("mode = %q, want the router's answer", mode)
	}
	if !model.sawUserContaining("This message comes with 1 image(s): logo.png.") {
		t.Error("the router was not told of the image")
	}
	if got := imagesNote(context.Background()); got != "" {
		t.Errorf("a turn with no images gets a note: %q", got)
	}
}
