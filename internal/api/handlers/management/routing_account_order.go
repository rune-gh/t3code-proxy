package management

import (
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// GetRoutingAccountOrder reports whether manual ordering is active for the
// configured strategy. Writes use the usual validated v8 config paths.
func (h *Handler) GetRoutingAccountOrder(c *gin.Context) {
	h.mu.Lock()
	enabled := false
	orders := make(map[string][]string)
	if h.cfg != nil {
		enabled = strings.EqualFold(strings.TrimSpace(h.cfg.Routing.Strategy), "soonest-reset-first")
		for provider, order := range h.cfg.Routing.AccountOrder {
			if len(order) > 0 {
				orders[provider] = append([]string(nil), order...)
			}
		}
	}
	h.mu.Unlock()
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, gin.H{"enabled": enabled, "orders": orders})
}
