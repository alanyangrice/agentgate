// Package control runs the scaling decision against real programs. At
// every look it asks the pool which servers exist, asks each gateway what
// it sees, decides how many servers the load needs, and starts, drains or
// stops servers to get there.
//
// It keeps nothing that it could not rebuild by looking again. A step that
// failed is simply asked for at the next look, and an autoscaler that was
// restarted carries on from what is true now.
package control

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/alanyangrice/agentgate/internal/admission"
	"github.com/alanyangrice/agentgate/internal/registry"
)

// Gateway is one gateway the autoscaler reads its counts from.
type Gateway struct {
	// URL is where the gateway listens, such as http://localhost:8080.
	URL string
	// Key is a gateway key. The two views below are refused without one.
	Key string
}

// View is what one gateway reported at one look.
type View struct {
	// Line is the waiting line: who waits, what each server holds, and
	// the conversations seen lately.
	Line admission.Snapshot
	// Servers has every server the gateway has heard from, with the
	// state each reports and how many of this gateway's requests run
	// there. A draining server is here and not in Line.
	Servers []ServerView
}

// ServerView is one server as a gateway sees it.
type ServerView struct {
	registry.Status
	Running int `json:"running"`
}

// look reads both of a gateway's views.
func (g Gateway) look(ctx context.Context, client *http.Client) (View, error) {
	var v View
	if err := g.get(ctx, client, "/debug/admission", &v.Line); err != nil {
		return View{}, err
	}
	var servers struct {
		Servers []ServerView `json:"servers"`
	}
	if err := g.get(ctx, client, "/debug/servers", &servers); err != nil {
		return View{}, err
	}
	v.Servers = servers.Servers
	return v, nil
}

func (g Gateway) get(ctx context.Context, client *http.Client, path string, into any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.URL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+g.Key)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("gateway %s: %w", g.URL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("gateway %s%s answered %d", g.URL, path, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(into); err != nil {
		return fmt.Errorf("gateway %s%s: %w", g.URL, path, err)
	}
	return nil
}

// drain tells a model server to stop taking new requests, or with false to
// take them again. This is the fake server's own switch. A real model
// server will need a small program beside it that does the same.
func drain(ctx context.Context, client *http.Client, serverURL string, draining bool) error {
	body, _ := json.Marshal(map[string]bool{"draining": draining})
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, serverURL+"/fake/drain", bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s/fake/drain answered %d", serverURL, resp.StatusCode)
	}
	return nil
}
