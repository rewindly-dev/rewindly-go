package model

type PostID int64

const InvalidPostID PostID = 0

type Post struct {
	ID    PostID
	Title string
}

func NewInvalidPost() Post {
	return Post{
		ID: InvalidPostID,
	}
}

func (p *Post) IsValid() bool {
	return p.ID > InvalidPostID
}
