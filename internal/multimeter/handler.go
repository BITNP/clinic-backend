package multimeter

import (
	"context"
	"errors"
	"net/http"

	"clinic-backend/internal/storage"

	"github.com/gin-gonic/gin"
)

// DownloadStorage verifies executable objects and creates signed download URLs.
type DownloadStorage interface {
	Head(ctx context.Context, key string) (storage.ObjectMetadata, error)
	PresignGet(ctx context.Context, key string) (storage.SignedRequest, error)
}

// Handler serves public multimeter download links.
type Handler struct {
	storage DownloadStorage
}

// NewHandler creates a multimeter download handler.
func NewHandler(storage DownloadStorage) *Handler {
	return &Handler{storage: storage}
}

type downloadResponse struct {
	Platform    Platform `json:"platform"`
	DownloadURL *string  `json:"downloadUrl"`
}

// Download selects the executable matching the requester's platform.
func (h *Handler) Download(c *gin.Context) {
	c.Header("Accept-CH", "Sec-CH-UA-Platform, Sec-CH-UA-Arch")
	c.Header("Critical-CH", "Sec-CH-UA-Arch")
	c.Header("Vary", "User-Agent, Sec-CH-UA-Platform, Sec-CH-UA-Arch")
	c.Header("Cache-Control", "no-store")

	platform := classifyPlatform(
		c.Request.UserAgent(),
		c.GetHeader("Sec-CH-UA-Platform"),
		c.GetHeader("Sec-CH-UA-Arch"),
	)
	keys, ok := executableKeys(platform)
	if !ok {
		c.JSON(http.StatusOK, downloadResponse{Platform: platform})
		return
	}

	key, err := h.firstAvailableKey(c.Request.Context(), keys)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "multimeter download is unavailable"})
		return
	}

	signed, err := h.storage.PresignGet(c.Request.Context(), key)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not create multimeter download URL"})
		return
	}

	c.JSON(http.StatusOK, downloadResponse{
		Platform:    platform,
		DownloadURL: &signed.URL,
	})
}

func (h *Handler) firstAvailableKey(ctx context.Context, keys []string) (string, error) {
	for _, key := range keys {
		if _, err := h.storage.Head(ctx, key); err == nil {
			return key, nil
		} else if !errors.Is(err, storage.ErrObjectNotFound) {
			return "", err
		}
	}
	return "", storage.ErrObjectNotFound
}

const dxcompilerKey = "dxcompiler/dxcompiler.dll"

type dxcompilerDownloadResponse struct {
	DownloadURL string `json:"downloadUrl"`
}

// DXCompilerDownload returns a signed URL for the shared Windows shader compiler DLL.
func (h *Handler) DXCompilerDownload(c *gin.Context) {
	c.Header("Cache-Control", "no-store")

	if _, err := h.storage.Head(c.Request.Context(), dxcompilerKey); err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "dxcompiler download is unavailable"})
		return
	}

	signed, err := h.storage.PresignGet(c.Request.Context(), dxcompilerKey)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not create dxcompiler download URL"})
		return
	}

	c.JSON(http.StatusOK, dxcompilerDownloadResponse{DownloadURL: signed.URL})
}
