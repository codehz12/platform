package auth

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
)

// allowedPublicJWKMembers 是公钥 JWK 允许出现的成员白名单。
//
// kty/crv/x/y 是 P-256 公钥必需字段；use/key_ops/alg/kid/ext 是 WebCrypto
// 导出公钥时可能携带的标准公有元数据（接受但不持久化）。任何其他成员
// （尤其是 d、p、q、dp、dq、qi、oth 等私钥参数）一律拒绝。
var allowedPublicJWKMembers = map[string]struct{}{
	"kty":     {},
	"crv":     {},
	"x":       {},
	"y":       {},
	"use":     {},
	"key_ops": {},
	"alg":     {},
	"kid":     {},
	"ext":     {},
}

// canonicalECJWK 是持久化/返回时使用的规范公钥 JWK（只含公开字段）。
type canonicalECJWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

// parsePublicKeyJWK 校验并解析提交/存储的公钥 JWK。
//
// 要求：
//   - 合法 JSON 对象，大小不超过 maxPublicKeyJWKBytes；
//   - 仅含公有成员（拒绝 d 等任何私钥参数与未知成员）；
//   - kty="EC"、crv="P-256"；
//   - x/y 为无填充 base64url、解码后各 32 字节（规范编码）；
//   - (x,y) 是 P-256 曲线上的有效非无穷远点。
//
// 返回解析出的公钥与只含 kty/crv/x/y 的规范 JWK。
func parsePublicKeyJWK(raw []byte) (*ecdsa.PublicKey, json.RawMessage, error) {
	if len(raw) == 0 || len(raw) > maxPublicKeyJWKBytes {
		return nil, nil, errors.New("public key JWK has an invalid size")
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil || members == nil {
		return nil, nil, errors.New("public key is not a JWK object")
	}
	for name := range members {
		if _, ok := allowedPublicJWKMembers[name]; !ok {
			return nil, nil, fmt.Errorf("public key JWK has an unsupported member %q", name)
		}
	}

	kty, err := jwkStringMember(members, "kty")
	if err != nil {
		return nil, nil, err
	}
	crv, err := jwkStringMember(members, "crv")
	if err != nil {
		return nil, nil, err
	}
	xStr, err := jwkStringMember(members, "x")
	if err != nil {
		return nil, nil, err
	}
	yStr, err := jwkStringMember(members, "y")
	if err != nil {
		return nil, nil, err
	}
	if kty != "EC" || crv != "P-256" {
		return nil, nil, errors.New("public key must be EC P-256")
	}

	xBytes, err := decodeJWKCoordinate(xStr)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid x coordinate: %w", err)
	}
	yBytes, err := decodeJWKCoordinate(yStr)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid y coordinate: %w", err)
	}
	// 规范 base64url（无填充、无多余尾部位）。
	xCanonical := base64.RawURLEncoding.EncodeToString(xBytes)
	yCanonical := base64.RawURLEncoding.EncodeToString(yBytes)
	if xCanonical != xStr || yCanonical != yStr {
		return nil, nil, errors.New("coordinates must be canonical unpadded base64url")
	}

	// 用 crypto/ecdh 校验点确实在 P-256 上（且不是无穷远点）。
	uncompressed := make([]byte, 65)
	uncompressed[0] = 4
	copy(uncompressed[1:33], xBytes)
	copy(uncompressed[33:], yBytes)
	if _, err := ecdh.P256().NewPublicKey(uncompressed); err != nil {
		return nil, nil, errors.New("public key is not a valid P-256 point")
	}

	pub := &ecdsa.PublicKey{
		Curve: elliptic.P256(),
		X:     new(big.Int).SetBytes(xBytes),
		Y:     new(big.Int).SetBytes(yBytes),
	}
	canonical, err := json.Marshal(canonicalECJWK{
		Kty: "EC",
		Crv: "P-256",
		X:   xCanonical,
		Y:   yCanonical,
	})
	if err != nil {
		return nil, nil, errors.New("could not encode public key")
	}
	return pub, canonical, nil
}

func jwkStringMember(members map[string]json.RawMessage, name string) (string, error) {
	raw, ok := members[name]
	if !ok {
		return "", fmt.Errorf("public key JWK is missing %q", name)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("public key JWK member %q must be a string", name)
	}
	if s == "" {
		return "", fmt.Errorf("public key JWK member %q must not be empty", name)
	}
	return s, nil
}

func decodeJWKCoordinate(s string) ([]byte, error) {
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	if err != nil {
		return nil, errors.New("not unpadded base64url")
	}
	if len(b) != 32 {
		return nil, fmt.Errorf("decoded length is %d, want 32", len(b))
	}
	return b, nil
}
