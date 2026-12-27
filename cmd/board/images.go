package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"

	"github.com/jackc/pgx/v5"
)

// maxImage is the largest image the board stores. It keeps the base64 form
// within the 5 MB that models commonly accept.
const maxImage = 3_500_000

// imageTypes are the formats browsers and models can show. SVG is left out
// because it can carry scripts.
var imageTypes = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true}

// imageID matches the id of a stored image: the SHA-256 of its content.
var imageID = regexp.MustCompile(`[0-9a-f]{64}`)

var errNoImage = errors.New("no such image")

// AddImage stores an image and returns its id. Messages show it with the
// Markdown ![description](/images/<id>).
func (s *Store) AddImage(ctx context.Context, data []byte) (id string, err error) {
	kind := http.DetectContentType(data)
	if !imageTypes[kind] {
		return "", fmt.Errorf("only PNG, JPEG, GIF and WebP images are supported, not %s", kind)
	}
	if len(data) > maxImage {
		return "", errors.New("the image is larger than 3.5 MB")
	}
	sum := sha256.Sum256(data)
	id = hex.EncodeToString(sum[:])
	_, err = s.pool.Exec(ctx, "INSERT INTO images (id, type, data) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING", id, kind, data)
	return id, err
}

// Image returns a stored image and its media type.
func (s *Store) Image(ctx context.Context, id string) (data []byte, kind string, err error) {
	err = s.pool.QueryRow(ctx, "SELECT data, type FROM images WHERE id = $1", id).Scan(&data, &kind)
	if errors.Is(err, pgx.ErrNoRows) {
		err = errNoImage
	}
	return data, kind, err
}
