package httpx

import (
	"encoding/base64"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"ngame/pkg/errcode"
)

// protoFieldPlan 是消息字段的预计算描述，避免每次请求重复遍历 descriptor 字段列表。
type protoFieldPlan struct {
	fd   protoreflect.FieldDescriptor
	name string
}

// protoMessagePlan 是单个消息类型在进程内缓存的字段计划。
type protoMessagePlan struct {
	fields []protoFieldPlan
	// legacy 表示包含 google.protobuf.* 特殊类型，需要回退到 protojson 以保留其特殊 JSON 形态。
	legacy bool
}

var protoPlanCache sync.Map // map[protoreflect.FullName]*protoMessagePlan

// protoPlanFor 返回消息类型的字段计划，首次访问时从 descriptor 构建并缓存。
//
// descriptor 在进程生命周期内不可变，因此缓存无需失效机制；并发首次构建由 sync.Map 保证安全。
func protoPlanFor(desc protoreflect.MessageDescriptor) *protoMessagePlan {
	name := desc.FullName()
	if cached, ok := protoPlanCache.Load(name); ok {
		return cached.(*protoMessagePlan)
	}
	plan := &protoMessagePlan{}
	if isWellKnownDescriptor(desc) {
		plan.legacy = true
	}
	fields := desc.Fields()
	plan.fields = make([]protoFieldPlan, 0, fields.Len())
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)
		if containsWellKnown(fd) {
			plan.legacy = true
		}
		plan.fields = append(plan.fields, protoFieldPlan{fd: fd, name: string(fd.Name())})
	}
	actual, _ := protoPlanCache.LoadOrStore(name, plan)
	return actual.(*protoMessagePlan)
}

// containsWellKnown 检查字段本身或 map value 是否直接引用 google.protobuf.* 特殊类型。
func containsWellKnown(fd protoreflect.FieldDescriptor) bool {
	if fd.Kind() != protoreflect.MessageKind && fd.Kind() != protoreflect.GroupKind {
		return false
	}
	if fd.IsMap() {
		vfd := fd.MapValue()
		return (vfd.Kind() == protoreflect.MessageKind || vfd.Kind() == protoreflect.GroupKind) &&
			isWellKnownDescriptor(vfd.Message())
	}
	return isWellKnownDescriptor(fd.Message())
}

// isWellKnownDescriptor 判断是否为 protobuf 内置特殊类型（Timestamp/Duration/Any/Struct 等）。
func isWellKnownDescriptor(desc protoreflect.MessageDescriptor) bool {
	if desc == nil {
		return false
	}
	return strings.HasPrefix(string(desc.FullName()), "google.protobuf.")
}

// ProtoToMap 将 proto 消息按 proto 字段名（snake_case）转换为 JSON 兼容的 Go 对象结构。
//
// 语义对齐 protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true} 后再
// json.Unmarshal 的结果：保留空列表/零值字段、未设置的嵌套消息为 nil，
// 同时把 64 位整数保持为 json.Number（最终输出 JSON number 且不丢精度）。
func ProtoToMap(msg proto.Message) (map[string]any, error) {
	if msg == nil {
		return map[string]any{}, nil
	}
	rm := msg.ProtoReflect()
	if !rm.IsValid() {
		return map[string]any{}, nil
	}
	encoded := encodeProtoMessage(rm)
	out, ok := encoded.(map[string]any)
	if !ok {
		return map[string]any{}, nil
	}
	return out, nil
}

// ProtoToJSON 将 proto 消息转换为网关 JSON 字节（字段名 snake_case、64 位整数为 number）。
func ProtoToJSON(msg proto.Message) ([]byte, error) {
	m, err := ProtoToMap(msg)
	if err != nil {
		return nil, err
	}
	return json.Marshal(m)
}

// OKProto 输出成功响应，data 为按网关既有协议转换后的 proto JSON 对象。
func OKProto(c *gin.Context, msg proto.Message) {
	m, err := ProtoToMap(msg)
	if err != nil {
		Fail(c, errcode.Internal, "encode response failed")
		return
	}
	OK(c, m)
}

// encodeProtoMessage 基于 descriptor 直接构建 proto 的 JSON 兼容表示。
func encodeProtoMessage(msg protoreflect.Message) any {
	if !msg.IsValid() {
		return map[string]any{}
	}
	plan := protoPlanFor(msg.Descriptor())
	if plan.legacy {
		return legacyProtoMessageAny(msg)
	}
	out := make(map[string]any, len(plan.fields))
	for _, fp := range plan.fields {
		fd := fp.fd
		switch {
		case fd.IsList():
			list := msg.Get(fd).List()
			// EmitUnpopulated 要求空 repeated 输出为 [] 而不是 null。
			arr := make([]any, 0, list.Len())
			for i := 0; i < list.Len(); i++ {
				arr = append(arr, encodeProtoValue(fd, fd.Kind(), list.Get(i)))
			}
			out[fp.name] = arr
		case fd.IsMap():
			mp := msg.Get(fd).Map()
			obj := make(map[string]any, mp.Len())
			vfd := fd.MapValue()
			mp.Range(func(mk protoreflect.MapKey, mv protoreflect.Value) bool {
				obj[protoMapKeyString(mk, fd.MapKey().Kind())] = encodeProtoValue(vfd, vfd.Kind(), mv)
				return true
			})
			out[fp.name] = obj
		case fd.Kind() == protoreflect.MessageKind || fd.Kind() == protoreflect.GroupKind:
			// protojson 对未设置的 message 字段输出 null（即使开启 EmitUnpopulated）。
			if !msg.Has(fd) {
				out[fp.name] = nil
			} else {
				out[fp.name] = encodeProtoMessage(msg.Get(fd).Message())
			}
		default:
			// oneof 未选中的分支不输出，避免伪造不存在的字段。
			if fd.ContainingOneof() != nil && !msg.Has(fd) {
				continue
			}
			out[fp.name] = encodeProtoValue(fd, fd.Kind(), msg.Get(fd))
		}
	}
	return out
}

// encodeProtoValue 转换单个 proto 值为与 json.Unmarshal 后一致的类型。
//
// 32 位整数使用 float64（对齐 json.Unmarshal 的 any 默认数字类型），
// 64 位整数使用 json.Number 以同时满足“JSON number”和精度要求。
func encodeProtoValue(fd protoreflect.FieldDescriptor, kind protoreflect.Kind, v protoreflect.Value) any {
	switch kind {
	case protoreflect.BoolKind:
		return v.Bool()
	case protoreflect.EnumKind:
		return encodeEnum(fd.Enum(), v.Enum())
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		return float64(v.Int())
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return json.Number(strconv.FormatInt(v.Int(), 10))
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		return float64(v.Uint())
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return json.Number(strconv.FormatUint(v.Uint(), 10))
	case protoreflect.FloatKind, protoreflect.DoubleKind:
		f := v.Float()
		// protojson 将非有限浮点数序列化为字符串，保持同样语义避免 json.Marshal 报错。
		switch {
		case math.IsNaN(f):
			return "NaN"
		case math.IsInf(f, 1):
			return "Infinity"
		case math.IsInf(f, -1):
			return "-Infinity"
		default:
			return f
		}
	case protoreflect.StringKind:
		return v.String()
	case protoreflect.BytesKind:
		return base64.StdEncoding.EncodeToString(v.Bytes())
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return encodeProtoMessage(v.Message())
	default:
		return nil
	}
}

// encodeEnum 按 protojson 规则优先输出枚举名称；未定义数值退回数字。
func encodeEnum(desc protoreflect.EnumDescriptor, num protoreflect.EnumNumber) any {
	if desc != nil {
		if val := desc.Values().ByNumber(num); val != nil {
			return string(val.Name())
		}
	}
	return float64(num)
}

// protoMapKeyString 把非字符串 map key 按 protojson 规则转为字符串键。
func protoMapKeyString(mk protoreflect.MapKey, kind protoreflect.Kind) string {
	switch kind {
	case protoreflect.BoolKind:
		return strconv.FormatBool(mk.Bool())
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind,
		protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return strconv.FormatInt(mk.Int(), 10)
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind,
		protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return strconv.FormatUint(mk.Uint(), 10)
	default:
		return mk.String()
	}
}

// legacyProtoMessageAny 对包含 well-known type 的消息回退到 protojson，保证特殊类型形态兼容。
func legacyProtoMessageAny(msg protoreflect.Message) any {
	raw, err := protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}.Marshal(msg.Interface())
	if err != nil {
		return map[string]any{}
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return map[string]any{}
	}
	normalizeProtoJSON(msg, decoded)
	return decoded
}

// normalizeProtoJSON 递归将 protojson 输出中的 64 位整数字符串转换为 JSON 数字。
// 仅在 well-known type 回退路径使用，主路径直接由 descriptor 构建正确类型。
func normalizeProtoJSON(msg protoreflect.Message, value any) {
	obj, ok := value.(map[string]any)
	if !ok || !msg.IsValid() {
		return
	}
	fields := msg.Descriptor().Fields()
	for i := 0; i < fields.Len(); i++ {
		fd := fields.Get(i)
		key := string(fd.Name())
		raw, ok := obj[key]
		if !ok || raw == nil {
			continue
		}
		switch {
		case fd.IsList():
			list, ok := raw.([]any)
			if !ok {
				continue
			}
			if isProtoMessageKind(fd.Kind()) {
				ml := msg.Get(fd).List()
				for j := 0; j < len(list) && j < ml.Len(); j++ {
					normalizeProtoJSON(ml.Get(j).Message(), list[j])
				}
			} else if isProtoInt64Kind(fd.Kind()) {
				for j := range list {
					if s, ok := list[j].(string); ok {
						list[j] = json.Number(s)
					}
				}
			}
		case fd.IsMap():
			mp, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			valueKind := fd.MapValue().Kind()
			if isProtoMessageKind(valueKind) || isProtoInt64Kind(valueKind) {
				msg.Get(fd).Map().Range(func(mk protoreflect.MapKey, mv protoreflect.Value) bool {
					item, exists := mp[mk.String()]
					if !exists {
						return true
					}
					if isProtoMessageKind(valueKind) {
						normalizeProtoJSON(mv.Message(), item)
					} else if s, ok := item.(string); ok {
						mp[mk.String()] = json.Number(s)
					}
					return true
				})
			}
		default:
			if isProtoMessageKind(fd.Kind()) {
				normalizeProtoJSON(msg.Get(fd).Message(), raw)
			} else if isProtoInt64Kind(fd.Kind()) {
				if s, ok := raw.(string); ok {
					obj[key] = json.Number(s)
				}
			}
		}
	}
}

// isProtoMessageKind 判断字段是否为嵌套消息类型。
func isProtoMessageKind(kind protoreflect.Kind) bool {
	return kind == protoreflect.MessageKind || kind == protoreflect.GroupKind
}

// isProtoInt64Kind 判断字段是否属于会被 protojson 编码为字符串的 64 位整数类型。
func isProtoInt64Kind(kind protoreflect.Kind) bool {
	switch kind {
	case protoreflect.Int64Kind, protoreflect.Uint64Kind, protoreflect.Sint64Kind,
		protoreflect.Fixed64Kind, protoreflect.Sfixed64Kind:
		return true
	default:
		return false
	}
}
