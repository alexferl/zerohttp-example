package handlers

import (
	"net/http"
	"time"

	zh "github.com/alexferl/zerohttp"
	"github.com/alexferl/zerohttp/openapi"
	"github.com/alexferl/zerohttp/pagination"

	"github.com/alexferl/zerohttp-example/models"
	"github.com/alexferl/zerohttp-example/store"
)

// OrderItemRequest represents an item in an order request
type OrderItemRequest struct {
	RecordID string `json:"record_id" validate:"required"`
	Quantity int    `json:"quantity" validate:"required,min=1"`
}

// CreateOrderRequest represents an order creation request
type CreateOrderRequest struct {
	Items           []OrderItemRequest `json:"items" validate:"required,min=1,each"`
	ShippingAddress models.Address     `json:"shipping_address"`
}

// OrderItemResponse represents an item in an order response
type OrderItemResponse struct {
	RecordID string  `json:"record_id"`
	Title    string  `json:"title"`
	Artist   string  `json:"artist"`
	Price    float64 `json:"price"`
	Quantity int     `json:"quantity"`
}

// OrderResponse represents an order response
type OrderResponse struct {
	ID              string              `json:"id"`
	UserID          string              `json:"user_id"`
	Items           []OrderItemResponse `json:"items"`
	Total           float64             `json:"total"`
	Status          string              `json:"status"`
	ShippingAddress models.Address      `json:"shipping_address"`
	CreatedAt       string              `json:"created_at"`
	UpdatedAt       string              `json:"updated_at"`
}

// newOrderResponse creates an OrderResponse from an Order model
func newOrderResponse(order *models.Order) OrderResponse {
	items := make([]OrderItemResponse, len(order.Items))
	for i, item := range order.Items {
		items[i] = OrderItemResponse{
			RecordID: item.RecordID,
			Title:    item.Title,
			Artist:   item.Artist,
			Price:    item.Price,
			Quantity: item.Quantity,
		}
	}

	return OrderResponse{
		ID:              order.ID,
		UserID:          order.UserID,
		Items:           items,
		Total:           order.Total,
		Status:          string(order.Status),
		ShippingAddress: order.ShippingAddress,
		CreatedAt:       order.CreatedAt.Format(time.RFC3339),
		UpdatedAt:       order.UpdatedAt.Format(time.RFC3339),
	}
}

// CreateOrder handles POST /orders
// Idempotency is handled by the idempotency middleware (configured in main.go).
func (h *Handler) CreateOrder(_ http.ResponseWriter, r *http.Request, req *CreateOrderRequest) (*OrderResponse, error) {
	ctx := r.Context()

	// Get user ID from context (set by JWT middleware)
	userID := GetUserID(r)
	if userID == "" {
		return nil, zh.NewProblemDetail(http.StatusUnauthorized, "authentication required")
	}

	// Build order items and validate stock (atomically deduct stock)
	orderItems := make([]models.OrderItem, 0, len(req.Items))
	for _, itemReq := range req.Items {
		record, ok, err := h.store.GetRecord(ctx, itemReq.RecordID)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, zh.NewProblemDetail(http.StatusNotFound, "record not found: "+itemReq.RecordID)
		}

		if record.Archived {
			return nil, zh.NewProblemDetail(http.StatusConflict, "record is archived: "+itemReq.RecordID)
		}

		// Atomically decrement stock - prevents race conditions
		success, err := h.store.DecrementStock(ctx, itemReq.RecordID, itemReq.Quantity)
		if err != nil {
			return nil, err
		}
		if !success {
			return nil, zh.NewProblemDetail(http.StatusConflict, "insufficient stock for: "+record.Title)
		}

		orderItems = append(orderItems, models.OrderItem{
			RecordID: record.ID,
			Title:    record.Title,
			Artist:   record.Artist,
			Price:    record.Price,
			Quantity: itemReq.Quantity,
		})
	}

	// Create order
	order := models.NewOrder(models.OrderParams{
		UserID:          userID,
		Items:           orderItems,
		ShippingAddress: req.ShippingAddress,
	})

	// Save order
	if err := h.store.SaveOrder(ctx, order); err != nil {
		return nil, err
	}

	resp := newOrderResponse(order)
	return &resp, nil
}

// ListOrdersRequest represents query parameters for listing orders
type ListOrdersRequest struct {
	pagination.Request
	UserID string `query:"user_id"`
	Status string `query:"status" validate:"omitempty,oneof=pending confirmed shipped delivered cancelled"`
}

// ListOrdersResponse represents a list of orders response
type ListOrdersResponse struct {
	Items []OrderResponse `json:"items"`
}

// ListOrders handles GET /orders
func (h *Handler) ListOrders(w http.ResponseWriter, r *http.Request, req *ListOrdersRequest) (*ListOrdersResponse, error) {
	ctx := r.Context()

	// Get user ID from context
	userID := GetUserID(r)
	if userID == "" {
		return nil, zh.NewProblemDetail(http.StatusUnauthorized, "authentication required")
	}

	// Get user's role
	role := GetRole(r)

	// Determine which user ID to query
	queryUserID := userID
	if role == models.RoleAdmin && req.UserID != "" {
		queryUserID = req.UserID
	}

	// Get orders with pagination from store
	orders, total, err := h.store.GetOrdersByUser(ctx, store.OrderFilter{
		BaseFilter: store.BaseFilter{
			Page:    req.Page,
			PerPage: req.PerPage,
		},
		UserID: queryUserID,
		Status: req.Status,
	})
	if err != nil {
		return nil, err
	}

	// Apply pagination params for headers
	params := pagination.Params{
		Page:    req.Page,
		PerPage: req.PerPage,
	}.Defaults()

	// Set pagination headers
	params.WriteHeaders(w, r.URL, total)

	// Build response
	items := make([]OrderResponse, len(orders))
	for i, order := range orders {
		items[i] = newOrderResponse(order)
	}

	return &ListOrdersResponse{Items: items}, nil
}

// GetOrderRequest represents the path parameters for getting an order.
type GetOrderRequest struct {
	ID string `path:"id"`
}

// GetOrder handles GET /orders/{id}
func (h *Handler) GetOrder(_ http.ResponseWriter, r *http.Request, req *GetOrderRequest) (*OrderResponse, error) {
	ctx := r.Context()
	if req.ID == "" {
		return nil, zh.NewProblemDetail(http.StatusBadRequest, "order id is required")
	}

	order, ok, err := h.store.GetOrder(ctx, req.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, zh.NewProblemDetail(http.StatusNotFound, "order not found")
	}

	// Check ownership or admin
	userID := GetUserID(r)
	role := GetRole(r)
	if role != models.RoleAdmin && order.UserID != userID {
		return nil, zh.NewProblemDetail(http.StatusForbidden, "access denied")
	}

	resp := newOrderResponse(order)
	return &resp, nil
}

// CancelOrder handles POST /orders/{id}/cancel
func (h *Handler) CancelOrder(_ http.ResponseWriter, r *http.Request, req *GetOrderRequest) (*openapi.NoContent, error) {
	ctx := r.Context()
	if req.ID == "" {
		return nil, zh.NewProblemDetail(http.StatusBadRequest, "order id is required")
	}

	order, ok, err := h.store.GetOrder(ctx, req.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, zh.NewProblemDetail(http.StatusNotFound, "order not found")
	}

	// Check ownership or admin
	userID := GetUserID(r)
	role := GetRole(r)
	if role != models.RoleAdmin && order.UserID != userID {
		return nil, zh.NewProblemDetail(http.StatusForbidden, "access denied")
	}

	// Can only cancel pending orders
	if order.Status != models.OrderStatusPending {
		return nil, zh.NewProblemDetail(http.StatusConflict, "cannot cancel order with status: "+string(order.Status))
	}

	// Restore stock
	for _, item := range order.Items {
		record, ok, err := h.store.GetRecord(ctx, item.RecordID)
		if err != nil {
			return nil, err
		}
		if ok {
			record.Stock += item.Quantity
			record.UpdatedAt = time.Now()
			if err := h.store.SaveRecord(ctx, record); err != nil {
				return nil, err
			}
		}
	}

	// Update order status
	order.Status = models.OrderStatusCancelled
	order.UpdatedAt = time.Now()
	if err := h.store.SaveOrder(ctx, order); err != nil {
		return nil, err
	}

	return &openapi.NoContent{}, nil
}
