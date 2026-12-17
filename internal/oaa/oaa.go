// Package oaa 保存 OAA 用户资料结构，供会话快照、旧数据迁移与接口响应复用。
package oaa

type Avatar struct {
	URL string `json:"url"`
	URI string `json:"uri"`
}

type User struct {
	UserID     uint64 `json:"user_id"`
	StudentID  string `json:"student_id"`
	Username   string `json:"username"`
	Name       string `json:"name"`
	Email      string `json:"email"`
	Department string `json:"department"`
	Role       string `json:"role"`
	RoleLevel  uint64 `json:"role_level"`
	Avatar     Avatar `json:"avatar"`
}
