package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/majimtor/corinto/internal/webhook"
)

// sources serves the operations on webhook sources. Every one of them acts
// in the workspace of the key of the request, and in no other.
type sources struct {
	store *webhook.Sources
}

// shownSource is a source as the contract shows it: everything a workspace
// reads of it, which is everything but its secret.
type shownSource struct {
	ID    string              `json:"id"`
	Name  string              `json:"name"`
	State webhook.SourceState `json:"state"`
	// ReceptionPath is where the source posts its messages. It is a path
	// and not an address: the server does not know the name it is reached
	// by.
	ReceptionPath string    `json:"reception_path"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// showSource writes a source as the contract shows it. Times are given in
// UTC, whatever zone the database connection answers in.
func showSource(stored webhook.Source) shownSource {
	return shownSource{
		ID: stored.ID, Name: stored.Name, State: stored.State, ReceptionPath: receptionPath(stored.ID),
		CreatedAt: stored.CreatedAt.UTC(), UpdatedAt: stored.UpdatedAt.UTC(),
	}
}

func (s sources) create(w http.ResponseWriter, r *http.Request) {
	var sent struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
		// The contract let the body through and it still cannot be read.
		writeRejected(w, rejection{In: inBody, Field: "", Code: ReasonInvalid})
		return
	}
	created, secret, err := s.store.Create(r.Context(), principalOf(r.Context()).WorkspaceID, sent.Name)
	if err != nil {
		refuse(w, r, err)
		return
	}
	w.Header().Set("Location", "/v1/webhook-sources/"+created.ID)
	// The one response that carries a secret: it is written here and kept
	// nowhere, and what is stored of it no operation of a workspace reads.
	writeJSON(w, http.StatusCreated, struct {
		shownSource
		Secret string `json:"secret"`
	}{showSource(created), secret.Text()})
}

func (s sources) list(w http.ResponseWriter, r *http.Request) {
	found, err := s.store.List(r.Context(), principalOf(r.Context()).WorkspaceID)
	if err != nil {
		refuse(w, r, err)
		return
	}
	// A workspace without sources has an empty list, never a null.
	list := struct {
		Items []shownSource `json:"items"`
	}{Items: make([]shownSource, len(found))}
	for i, stored := range found {
		list.Items[i] = showSource(stored)
	}
	writeJSON(w, http.StatusOK, list)
}

func (s sources) get(w http.ResponseWriter, r *http.Request) {
	found, err := s.store.Get(r.Context(), principalOf(r.Context()).WorkspaceID, r.PathValue("id"))
	if err != nil {
		refuse(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, showSource(found))
}

func (s sources) disable(w http.ResponseWriter, r *http.Request) {
	s.switched(w, r, s.store.Disable)
}

func (s sources) enable(w http.ResponseWriter, r *http.Request) {
	s.switched(w, r, s.store.Enable)
}

// switched answers the two operations that move a source between its
// states.
func (s sources) switched(
	w http.ResponseWriter, r *http.Request,
	move func(ctx context.Context, workspaceID, id string) (webhook.Source, error),
) {
	moved, err := move(r.Context(), principalOf(r.Context()).WorkspaceID, r.PathValue("id"))
	if err != nil {
		refuse(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, showSource(moved))
}

func (s sources) delete(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Delete(r.Context(), principalOf(r.Context()).WorkspaceID, r.PathValue("id")); err != nil {
		refuse(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
