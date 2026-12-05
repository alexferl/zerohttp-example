package handlers

import (
	"net/http"
	"time"

	zh "github.com/alexferl/zerohttp"
	"github.com/alexferl/zerohttp/openapi"
	"github.com/alexferl/zerohttp/pagination"

	"github.com/alexferl/zerohttp-example/store"

	"github.com/alexferl/zerohttp-example/models"
)

// CreateUserRequest represents a user registration request
type CreateUserRequest struct {
	Email    string          `json:"email" validate:"required,email,lowercase"`
	Name     string          `json:"name" validate:"required,min=2,max=100"`
	Password string          `json:"password" validate:"required,min=12"`
	Address  *models.Address `json:"address,omitempty"`
}

// UserResponse represents a user response
type UserResponse struct {
	ID        string          `json:"id" validate:"required"`
	Email     string          `json:"email" validate:"required,email,lowercase"`
	Name      string          `json:"name" validate:"required"`
	Address   *models.Address `json:"address,omitempty"`
	Active    bool            `json:"active"`
	Role      models.Role     `json:"role" validate:"required"`
	CreatedAt string          `json:"created_at" validate:"required"`
	UpdatedAt string          `json:"updated_at" validate:"required"`
}

// newUserResponse creates a UserResponse from a User model
func newUserResponse(user *models.User) UserResponse {
	var addr *models.Address
	if user.Address != (models.Address{}) {
		addr = &user.Address
	}

	return UserResponse{
		ID:        user.ID,
		Email:     user.Email,
		Name:      user.Name,
		Address:   addr,
		Active:    user.Active,
		Role:      user.Role,
		CreatedAt: user.CreatedAt.Format(time.RFC3339),
		UpdatedAt: user.UpdatedAt.Format(time.RFC3339),
	}
}

// CreateUser handles POST /users
func (h *Handler) CreateUser(_ http.ResponseWriter, r *http.Request, req *CreateUserRequest) (*UserResponse, error) {
	ctx := r.Context()

	_, ok, err := h.store.GetUserByEmail(ctx, req.Email)
	if err != nil {
		return nil, err
	}
	if ok {
		return nil, zh.NewProblemDetail(http.StatusConflict, "user with this email already exists")
	}

	var addr models.Address
	if req.Address != nil {
		addr = *req.Address
	}
	user, err := models.NewUser(models.UserParams{
		Email:    req.Email,
		Name:     req.Name,
		Password: req.Password,
		Address:  addr,
		Role:     models.RoleUser,
	})
	if err != nil {
		return nil, zh.NewProblemDetail(http.StatusInternalServerError, "failed to create user")
	}

	if err := h.store.SaveUser(ctx, user); err != nil {
		return nil, err
	}

	resp := newUserResponse(user)
	return &resp, nil
}

// GetUserRequest represents the path parameters for getting a user.
type GetUserRequest struct {
	ID string `path:"id"`
}

// GetUser handles GET /users/{id}
func (h *Handler) GetUser(_ http.ResponseWriter, r *http.Request, req *GetUserRequest) (*UserResponse, error) {
	ctx := r.Context()
	if req.ID == "" {
		return nil, zh.NewProblemDetail(http.StatusBadRequest, "user id is required")
	}

	user, ok, err := h.store.GetUser(ctx, req.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, zh.NewProblemDetail(http.StatusNotFound, "user not found")
	}

	resp := newUserResponse(user)
	return &resp, nil
}

// UpdateUserRequest represents a profile update request
type UpdateUserRequest struct {
	ID      string          `path:"id" json:"-"`
	Name    string          `json:"name" validate:"omitempty,min=2,max=100"`
	Address *models.Address `json:"address,omitempty"`
}

// UpdateUser handles PATCH /users/{id}
func (h *Handler) UpdateUser(_ http.ResponseWriter, r *http.Request, req *UpdateUserRequest) (*UserResponse, error) {
	ctx := r.Context()
	if req.ID == "" {
		return nil, zh.NewProblemDetail(http.StatusBadRequest, "user id is required")
	}

	user, ok, err := h.store.GetUser(ctx, req.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, zh.NewProblemDetail(http.StatusNotFound, "user not found")
	}

	if req.Address != nil {
		user.Update(req.Name, *req.Address)
	} else {
		user.Update(req.Name, user.Address)
	}

	if err := h.store.SaveUser(ctx, user); err != nil {
		return nil, err
	}

	resp := newUserResponse(user)
	return &resp, nil
}

// DeactivateUser handles POST /users/{id}/deactivate
func (h *Handler) DeactivateUser(_ http.ResponseWriter, r *http.Request, req *GetUserRequest) (*openapi.NoContent, error) {
	ctx := r.Context()
	if req.ID == "" {
		return nil, zh.NewProblemDetail(http.StatusBadRequest, "user id is required")
	}

	user, ok, err := h.store.GetUser(ctx, req.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, zh.NewProblemDetail(http.StatusNotFound, "user not found")
	}

	user.Deactivate()

	if err := h.store.SaveUser(ctx, user); err != nil {
		return nil, err
	}

	return &openapi.NoContent{}, nil
}

// ListUsersResponse represents a list of users response
type ListUsersResponse struct {
	Items []UserResponse `json:"items"`
}

// ListUsers handles GET /users (admin only)
func (h *Handler) ListUsers(w http.ResponseWriter, r *http.Request, _ *openapi.NoBody) (*ListUsersResponse, error) {
	ctx := r.Context()

	// For now, use default pagination - could add query params later
	users, total, err := h.store.GetAllUsers(ctx, store.UserFilter{
		BaseFilter: store.BaseFilter{
			Page:    1,
			PerPage: 20,
		},
	})
	if err != nil {
		return nil, err
	}

	params := pagination.Params{
		Page:    1,
		PerPage: 20,
	}.Defaults()

	params.WriteHeaders(w, r.URL, total)

	response := make([]UserResponse, len(users))
	for i, user := range users {
		response[i] = newUserResponse(user)
	}

	return &ListUsersResponse{Items: response}, nil
}
