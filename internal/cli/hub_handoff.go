package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/gitmoot/gitmoot/internal/config"
	"github.com/gitmoot/gitmoot/internal/db"
	"github.com/gitmoot/gitmoot/internal/hub"
)

// registerHubHandoffEndpoints serves recipient handoff responses under the
// existing messages allow group. Sender-only send and cancel stay local-only.
func registerHubHandoffEndpoints(handle func(string, hubHandler), store *db.Store) {
	handle("POST /v1/messages/{id}/handoff", func(ctx context.Context, caller hub.Caller, _ config.OrgConfig, r *http.Request) (int, any, error) {
		id, err := hubMessageID(r)
		if err != nil {
			return http.StatusBadRequest, nil, err
		}
		var input struct {
			Action string `json:"action"`
			Text   string `json:"text"`
			Until  string `json:"until"`
		}
		if err := decodeHubBody(r, &input); err != nil {
			return http.StatusBadRequest, nil, err
		}
		action := strings.ToLower(strings.TrimSpace(input.Action))
		if !isRemoteHandoffResponseAction(action) {
			return http.StatusBadRequest, nil, fmt.Errorf("handoff action %q is not served by the hub", action)
		}
		until, err := parseHandoffUntil(action, input.Until)
		if err != nil {
			return http.StatusBadRequest, nil, err
		}
		message, err := store.UpdateHubHandoff(ctx, caller.Machine.ID, id, caller.Role, action, input.Text, until)
		if errors.Is(err, sql.ErrNoRows) {
			return http.StatusNotFound, nil, errors.New("message not found or not visible to this role")
		}
		if errors.Is(err, db.ErrHandoffRole) {
			return http.StatusForbidden, nil, err
		}
		if err != nil {
			return http.StatusBadRequest, nil, err
		}
		return http.StatusCreated, newMessageJSON(message), nil
	})
}
