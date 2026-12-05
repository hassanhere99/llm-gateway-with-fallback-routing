package server

import (
	"encoding/json"
	"net/http"

	"github.com/hassanhere99/llm-gateway-with-fallback-routing/internal/api"
)

func (s *Server) handleModels(w http.ResponseWriter, _ *http.Request) {
	aliases := s.cfg.Aliases()
	list := api.ModelList{Object: "list", Data: make([]api.Model, 0, len(aliases))}
	for _, a := range aliases {
		list.Data = append(list.Data, api.Model{ID: a, Object: "model", Created: s.started.Unix(), OwnedBy: "gateway"})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(list)
}
