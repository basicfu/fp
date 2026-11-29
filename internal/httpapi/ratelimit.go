package httpapi

import (
	"net/http"

	"github.com/basicfu/fp/internal/ratelimit"
	"github.com/basicfu/fp/internal/service"
)

type rateLimitHandler struct {
	svc *service.RateLimitAdmin
}

type rateRuleDTO struct {
	Key            string           `json:"key"`
	Group          string           `json:"group"`
	Label          string           `json:"label"`
	Dim            string           `json:"dim"`
	DimLabel       string           `json:"dimLabel"`
	Kind           ratelimit.Kind   `json:"kind"`
	ResetOnSuccess bool             `json:"resetOnSuccess"`
	Executor       string           `json:"executor"`
	Engine         string           `json:"engine"`
	Observe        bool             `json:"observe"`
	Msg            string           `json:"msg"`
	Defaults       []ratelimit.Tier `json:"defaults"`
	// Tiers 为空数组表示用默认值。
	Tiers []ratelimit.Tier `json:"tiers"`
}

type rateLimitsDTO struct {
	Seq   int64         `json:"seq"`
	Rules []rateRuleDTO `json:"rules"`
}

type saveRateLimitsRequest struct {
	Seq   int64                       `json:"seq"`
	Rules map[string][]ratelimit.Tier `json:"rules"`
}

func (h *rateLimitHandler) get(w http.ResponseWriter, r *http.Request) {
	appID, err := pathUUID(r, "id")
	if err != nil {
		writeError(w, err)
		return
	}
	seq, rules, err := h.svc.List(r.Context(), appID)
	if err != nil {
		writeError(w, err)
		return
	}
	out := rateLimitsDTO{Seq: seq, Rules: make([]rateRuleDTO, 0, len(rules))}
	for _, v := range rules {
		tiers := v.Tiers
		if tiers == nil {
			tiers = []ratelimit.Tier{}
		}
		out.Rules = append(out.Rules, rateRuleDTO{
			Key: v.Key, Group: v.Group, Label: v.Label, Dim: v.Dim, DimLabel: ratelimit.DimLabel(v.Dim), Kind: v.Kind,
			ResetOnSuccess: v.ResetOnSuccess, Executor: v.Executor, Engine: v.Engine, Observe: v.Observe, Msg: v.Msg,
			Defaults: v.Defaults, Tiers: tiers,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *rateLimitHandler) save(w http.ResponseWriter, r *http.Request) {
	appID, err := pathUUID(r, "id")
	if err != nil {
		writeError(w, err)
		return
	}
	var req saveRateLimitsRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, err)
		return
	}
	seq, err := h.svc.Save(r.Context(), appID, req.Seq, req.Rules)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, saveConfigResponse{Seq: seq})
}
