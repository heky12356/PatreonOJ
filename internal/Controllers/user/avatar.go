package user

import (
	"errors"
	"net/http"

	"patreonoj/internal/oss"
	usersvc "patreonoj/internal/services/user"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// AvatarHandler serves GET /user/:uuid/avatar. Gin shares the :id parameter with /home.
func AvatarHandler(db *gorm.DB, store *oss.OSS, bucket string) gin.HandlerFunc {
	return AvatarHandlerWithService(usersvc.NewAvatarService(db, store, bucket))
}

// AvatarHandlerWithService 使用共享的 AvatarService 提供头像响应，便于与用户更新联动失效缓存。
func AvatarHandlerWithService(avatars *usersvc.AvatarService) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "private, no-store")
		c.Header("X-Content-Type-Options", "nosniff")
		body, err := avatars.Image(c.Request.Context(), c.Param("id"))
		if errors.Is(err, usersvc.ErrUserNotFound) {
			c.Status(http.StatusNotFound)
			return
		}
		if err != nil {
			c.Status(http.StatusInternalServerError)
			return
		}
		c.Data(http.StatusOK, "image/png", body)
	}
}
