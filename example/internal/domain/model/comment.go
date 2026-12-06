package model

type CommentID int64

const InvalidCommentID CommentID = 0

type Comment struct {
	ID CommentID
}

func NewInvalidComment() Comment {
	return Comment{
		ID: InvalidCommentID,
	}
}

func (p *Comment) IsValid() bool {
	return p.ID > InvalidCommentID
}
