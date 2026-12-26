package repository

import (
	"database/sql"
	"errors"

	"github.com/rewindly-dev/rewindly-go/example/internal/domain/model"
)

type PostRepository struct {
	database *sql.DB
}

func NewPostRepository(database *sql.DB) *PostRepository {
	return &PostRepository{
		database: database,
	}
}

func (r *PostRepository) Create(title string) (model.Post, error) {
	result, err := r.database.Exec("INSERT INTO posts (title) VALUES (?)", title)
	if err != nil {
		return model.NewInvalidPost(), err
	}

	id, err := result.LastInsertId()
	if err != nil {
		return model.NewInvalidPost(), err
	}

	return r.Find(model.PostID(id))
}

func (r *PostRepository) Delete(id model.PostID) error {
	_, err := r.database.Exec("DELETE FROM posts WHERE id = ?", id)
	return err
}

func (r *PostRepository) Find(id model.PostID) (model.Post, error) {
	var post model.Post
	err := r.database.QueryRow("SELECT id, title FROM posts WHERE id = ?", id).Scan(&post.ID, &post.Title)
	return post, err
}

func (r *PostRepository) FindAll() (posts []model.Post, err error) {
	rows, err := r.database.Query("SELECT id, title FROM posts ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()

	posts = make([]model.Post, 0)
	for rows.Next() {
		var post model.Post
		if err := rows.Scan(&post.ID, &post.Title); err != nil {
			return nil, err
		}
		posts = append(posts, post)
	}

	return posts, rows.Err()
}

func (r *PostRepository) Update(id model.PostID, title string) (model.Post, error) {
	_, err := r.database.Exec("UPDATE posts SET title = ? WHERE id = ?", title, id)
	if err != nil {
		return model.NewInvalidPost(), err
	}

	return r.Find(id)
}
