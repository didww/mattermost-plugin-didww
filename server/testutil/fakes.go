// Package testutil holds fakes of the Mattermost services the plugin's packages use.
package testutil

import (
	"errors"
	"sync"

	"github.com/mattermost/mattermost/server/public/model"
)

// Posts is an in-memory stand-in for pluginapi.PostService.
type Posts struct {
	mu         sync.Mutex
	ByID       map[string]*model.Post
	Created    []*model.Post
	Updated    []*model.Post
	Deleted    []string
	Reactions  []*model.Reaction
	Ephemerals []*model.Post
	// FailCreate makes CreatePost fail.
	FailCreate bool
}

func NewPosts() *Posts {
	return &Posts{ByID: map[string]*model.Post{}}
}

func (p *Posts) CreatePost(post *model.Post) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.FailCreate {
		return errors.New("create failed")
	}
	if post.RootId != "" {
		if root, ok := p.ByID[post.RootId]; !ok || root.DeleteAt != 0 {
			return errors.New("root not found")
		}
	}
	post.Id = model.NewId()
	stored := post.Clone()
	p.ByID[post.Id] = stored
	p.Created = append(p.Created, stored)
	return nil
}

func (p *Posts) GetPost(postID string) (*model.Post, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	post, ok := p.ByID[postID]
	if !ok {
		return nil, errors.New("not found")
	}
	return post.Clone(), nil
}

func (p *Posts) UpdatePost(post *model.Post) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.ByID[post.Id]; !ok {
		return errors.New("not found")
	}
	stored := post.Clone()
	p.ByID[post.Id] = stored
	p.Updated = append(p.Updated, stored)
	return nil
}

func (p *Posts) AddReaction(reaction *model.Reaction) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Reactions = append(p.Reactions, reaction)
	return nil
}

func (p *Posts) SendEphemeralPost(userID string, post *model.Post) {
	p.mu.Lock()
	defer p.mu.Unlock()
	post.UserId = userID
	p.Ephemerals = append(p.Ephemerals, post)
}

// DeletePost soft-deletes a post and records its ID.
func (p *Posts) DeletePost(postID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	post, ok := p.ByID[postID]
	if !ok {
		return errors.New("not found")
	}
	post.DeleteAt = model.GetMillis()
	p.Deleted = append(p.Deleted, postID)
	return nil
}

// Delete soft-deletes a post.
func (p *Posts) Delete(postID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if post, ok := p.ByID[postID]; ok {
		post.DeleteAt = model.GetMillis()
	}
}

// Users is an in-memory stand-in for pluginapi.UserService.
type Users struct {
	ByID   map[string]*model.User
	Admins map[string]bool
}

func NewUsers() *Users {
	return &Users{ByID: map[string]*model.User{}, Admins: map[string]bool{}}
}

// Add registers a user and returns its ID.
func (u *Users) Add(username string, isBot, isAdmin bool) string {
	id := model.NewId()
	u.ByID[id] = &model.User{Id: id, Username: username, IsBot: isBot}
	u.Admins[id] = isAdmin
	return id
}

func (u *Users) Get(userID string) (*model.User, error) {
	if user, ok := u.ByID[userID]; ok {
		return user, nil
	}
	return nil, errors.New("not found")
}

func (u *Users) HasPermissionTo(userID string, permission *model.Permission) bool {
	return permission.Id == model.PermissionManageSystem.Id && u.Admins[userID]
}

// Logger discards log lines.
type Logger struct{}

func (Logger) Warn(string, ...any)  {}
func (Logger) Error(string, ...any) {}
