package handler

import (
	"github.com/gin-gonic/gin"
	"google.golang.org/protobuf/proto"

	"ngame/pkg/httpx"
)

// okProto 在通用下游调用成功后输出统一 proto JSON；失败时复用网关 gRPC 错误映射。
//
// 统一走 httpx.OKProto 的 descriptor 直接编码路径，避免各领域 handler 重复维护字段映射，
// 同时保持 64 位整数为 JSON number 的既有协议。
func okProto(c *gin.Context, msg proto.Message, err error) {
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OKProto(c, msg)
}
