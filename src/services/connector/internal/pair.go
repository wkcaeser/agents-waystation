package internal

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"time"

	"github.com/google/uuid"
)

type PairResponse struct {
	ConnectorID string `json:"connectorId"`
	DeviceID    string `json:"deviceId"`
	UserID      string `json:"userId"`
	Token       string `json:"token"`
	HostKind    string `json:"hostKind"`
}

// PairError reports a non-200 pairing response. The CLI deliberately does not
// print Body because a server may echo request details; the long-running
// connector keeps the historical body-in-message behavior.
type PairError struct {
	StatusCode int
	Status     string
	Body       string
}

func (e *PairError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("pairing failed (%s)", e.Status)
	}
	return fmt.Sprintf("pairing failed (%s): %s", e.Status, e.Body)
}

func Pair(ctx context.Context, cfg Config, state State) (State, error) {
	if strings.TrimSpace(cfg.PairCode) == "" {
		return state, nil
	}
	payload := map[string]any{
		"code": cfg.PairCode, "deviceId": state.DeviceID, "deviceName": state.Hostname,
		"hostname": state.Hostname, "platform": runtime.GOOS + "/" + runtime.GOARCH,
		"version": ConnectorVersion, "hostKind": state.HostKind,
	}
	body, _ := json.Marshal(payload)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.ServerURL+"/api/v1/connectors/pair", bytes.NewReader(body))
	if err != nil {
		return state, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return state, err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return state, &PairError{StatusCode: resp.StatusCode, Status: resp.Status, Body: strings.TrimSpace(string(data))}
	}
	var paired PairResponse
	if err := json.Unmarshal(data, &paired); err != nil {
		return state, err
	}
	if paired.Token == "" {
		return state, fmt.Errorf("pairing returned no token")
	}
	state.Token = paired.Token
	state.ServerURL = normalizedServerURL(cfg.ServerURL)
	if paired.DeviceID != "" {
		state.DeviceID = paired.DeviceID
	}
	if paired.HostKind != "" {
		state.HostKind = paired.HostKind
	}
	if state.DeviceID == "" {
		state.DeviceID = uuid.Must(uuid.NewV7()).String()
	}
	return state, nil
}
