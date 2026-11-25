package handler

import (
	"errors"
	"net/http"
	"strings"

	"backend/internal/service"
	"backend/internal/upstream"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// ChannelAdminHandler exposes channel CRUD + upstream model import under
// /admin/api/channels*. Replaces the old token/account admin surface.
type ChannelAdminHandler struct {
	channels *service.ChannelService
}

func NewChannelAdminHandler(channels *service.ChannelService) *ChannelAdminHandler {
	return &ChannelAdminHandler{channels: channels}
}

func (h *ChannelAdminHandler) List(c *gin.Context) {
	data, err := h.channels.List(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to load channels"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": data})
}

// ListBalances probes upstream balances separately from the channel list so a
// slow/unreachable upstream cannot delay the list (vivid parity).
func (h *ChannelAdminHandler) ListBalances(c *gin.Context) {
	data, err := h.channels.ListBalances(c.Request.Context())
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"detail": "failed to load channel balances"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": data})
}

func (h *ChannelAdminHandler) Save(c *gin.Context) {
	var body service.SaveChannelDto
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "invalid request body"})
		return
	}
	body.BaseURL = strings.TrimSpace(body.BaseURL)
	ch, warning, err := h.channels.Save(c.Request.Context(), body)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"detail": "channel not found"})
			return
		}
		c.JSON(http.StatusBadRequest, gin.H{"detail": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "id": ch.ID, "warning": warning})
}

func (h *ChannelAdminHandler) Delete(c *gin.Context) {
	var body struct {
		ID string `json:"id"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || strings.TrimSpace(body.ID) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "channel id required"})
		return
	}
	if err := h.channels.Delete(c.Request.Context(), body.ID); err != nil {
		switch {
		case errors.Is(err, gorm.ErrRecordNotFound):
			c.JSON(http.StatusNotFound, gin.H{"detail": "channel not found"})
		case errors.Is(err, service.ErrChannelBusy):
			c.JSON(http.StatusBadRequest, gin.H{"detail": err.Error()})
		default:
			c.JSON(http.StatusInternalServerError, gin.H{"detail": err.Error()})
		}
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// FetchModels proxies GET /v1/models on a channel (stored creds or ad-hoc
// base_url+api_key for a not-yet-saved channel form).
func (h *ChannelAdminHandler) FetchModels(c *gin.Context) {
	var body service.FetchModelsDto
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "invalid request body"})
		return
	}
	items, err := h.channels.FetchModels(c.Request.Context(), body)
	if err != nil {
		writeUpstreamErr(c, err)
		return
	}
	if items == nil {
		items = []upstream.RemoteModel{}
	}
	c.JSON(http.StatusOK, gin.H{"data": items})
}

// SyncModels manually re-runs the full upstream model sync on a saved channel
// (new models bound, disappeared ones unbound; local models/prices retained).
func (h *ChannelAdminHandler) SyncModels(c *gin.Context) {
	var body struct {
		ID string `json:"id"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || strings.TrimSpace(body.ID) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "channel id required"})
		return
	}
	msg, err := h.channels.SyncModels(c.Request.Context(), body.ID)
	if err != nil {
		writeUpstreamErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "message": msg})
}

// ImportModels binds the ticked upstream models to the channel (creating local
// model rows on first import).
func (h *ChannelAdminHandler) ImportModels(c *gin.Context) {
	var body struct {
		ID                 string                     `json:"id"`
		Models             []service.ChannelModelSpec `json:"models"`
		RemoveMissing      []string                   `json:"remove_missing"`
		RemoveMissingCamel []string                   `json:"removeMissing"` // vivid 同款字段名,兼容
	}
	if err := c.ShouldBindJSON(&body); err != nil || strings.TrimSpace(body.ID) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"detail": "channel id required"})
		return
	}
	removeMissing := body.RemoveMissing
	if len(removeMissing) == 0 {
		removeMissing = body.RemoveMissingCamel
	}
	res, err := h.channels.ImportModels(c.Request.Context(), body.ID, body.Models, removeMissing)
	if err != nil {
		writeUpstreamErr(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"ok": true, "message": service.ImportSummary(res)})
}

// writeUpstreamErr translates channel/upstream errors into sensible admin
// responses: auth / validation errors are 400, transient upstream failures are
// 502, and a missing channel is 404.
func writeUpstreamErr(c *gin.Context, err error) {
	switch {
	case errors.Is(err, upstream.ErrAuth):
		c.JSON(http.StatusBadRequest, gin.H{"detail": "上游鉴权失败：" + err.Error()})
	case errors.Is(err, upstream.ErrInvalid):
		c.JSON(http.StatusBadRequest, gin.H{"detail": err.Error()})
	case errors.Is(err, gorm.ErrRecordNotFound):
		c.JSON(http.StatusNotFound, gin.H{"detail": "channel not found"})
	case errors.Is(err, upstream.ErrRetryable):
		c.JSON(http.StatusBadGateway, gin.H{"detail": "上游请求失败：" + err.Error()})
	default:
		// Business/validation errors from the channel service (stale preview,
		// changed connection, invalid spec, ...) are caller-fixable.
		c.JSON(http.StatusBadRequest, gin.H{"detail": err.Error()})
	}
}
