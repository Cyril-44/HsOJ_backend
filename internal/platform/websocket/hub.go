package websocket

import (
	"github.com/gorilla/websocket"
	"net/http"
	"sync"
)

type Event struct {
	Type string `json:"type"`
	Data any    `json:"data"`
}
type Hub struct {
	mu       sync.RWMutex
	clients  map[*websocket.Conn]struct{}
	upgrader websocket.Upgrader
}

func New(origins []string) *Hub {
	return &Hub{clients: map[*websocket.Conn]struct{}{}, upgrader: websocket.Upgrader{CheckOrigin: func(r *http.Request) bool {
		if len(origins) == 0 {
			return true
		}
		for _, o := range origins {
			if o == r.Header.Get("Origin") {
				return true
			}
		}
		return false
	}}}
}
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c, e := h.upgrader.Upgrade(w, r, nil)
	if e != nil {
		return
	}
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	defer func() { h.mu.Lock(); delete(h.clients, c); h.mu.Unlock(); _ = c.Close() }()
	for {
		if _, _, e := c.ReadMessage(); e != nil {
			return
		}
	}
}
func (h *Hub) Publish(e Event) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.clients {
		_ = c.WriteJSON(e)
	}
}
