package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/monikalnbo/relay-gateway/internal/application/ports"
	"github.com/monikalnbo/relay-gateway/internal/domain/requestid"
	"golang.org/x/crypto/bcrypt"
)

// Keyring C2 版本化 AEAD 密钥环（AES-256-GCM）。
// 密文格式：[4字节大端 version][12字节 nonce][GCM 密文+tag]
// 轮换期支持新旧版本双解，全部重加密校验后再切换主版本。
type Keyring struct {
	mu            sync.RWMutex
	activeVersion int
	pendingVer    int
	keys          map[int][]byte
	persistPath   string
}

type keyringFile struct {
	ActiveVersion int            `json:"active_version"`
	Keys          map[string]string `json:"keys"` // version -> hex key (32 bytes)
}

// NewKeyringFromBytes 用 32 字节主密钥构造内存密钥环（测试/启动复用）。
func NewKeyringFromBytes(key []byte) (*Keyring, error) {
	if len(key) != 32 {
		return nil, errors.New("crypto: master key must be exactly 32 bytes")
	}
	cp := make([]byte, 32)
	copy(cp, key)
	return &Keyring{
		activeVersion: 1,
		keys:          map[int][]byte{1: cp},
	}, nil
}

// LoadKeyringFromFile 支持两种 0400 文件格式：
// 1) 原始 32 字节 / 64 位 hex 字符串（install.sh 默认生成）
// 2) 多版本 keyring JSON（Master Key 轮换后持久化）
func LoadKeyringFromFile(path string) (*Keyring, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read master key %q: %w", path, err)
	}
	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, "{") {
		var kf keyringFile
		if err := json.Unmarshal([]byte(trimmed), &kf); err != nil {
			return nil, fmt.Errorf("parse keyring json: %w", err)
		}
		if kf.ActiveVersion <= 0 || len(kf.Keys) == 0 {
			return nil, errors.New("crypto: invalid keyring json")
		}
		keys := make(map[int][]byte, len(kf.Keys))
		for vs, kh := range kf.Keys {
			v, err := strconv.Atoi(vs)
			if err != nil || v <= 0 {
				return nil, fmt.Errorf("crypto: invalid key version %q", vs)
			}
			kb, err := hex.DecodeString(strings.TrimSpace(kh))
			if err != nil || len(kb) != 32 {
				return nil, fmt.Errorf("crypto: key version %d must be 32-byte hex", v)
			}
			keys[v] = kb
		}
		if _, ok := keys[kf.ActiveVersion]; !ok {
			return nil, errors.New("crypto: active key version missing from keyring")
		}
		return &Keyring{
			activeVersion: kf.ActiveVersion,
			keys:          keys,
			persistPath:   path,
		}, nil
	}

	var key []byte
	if len(raw) == 32 {
		key = raw
	} else {
		decoded, err := hex.DecodeString(trimmed)
		if err != nil || len(decoded) != 32 {
			return nil, errors.New("crypto: master key must be 32 raw bytes or 64 hex chars")
		}
		key = decoded
	}
	kr, err := NewKeyringFromBytes(key)
	if err != nil {
		return nil, err
	}
	kr.persistPath = path
	return kr, nil
}

func (k *Keyring) ActiveVersion() int {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.activeVersion
}

// Encrypt 使用当前待提交新版本（若处于轮换中）或主版本加密。
func (k *Keyring) Encrypt(plaintext []byte) (int, []byte, error) {
	k.mu.RLock()
	ver := k.activeVersion
	if k.pendingVer > 0 {
		ver = k.pendingVer
	}
	key := k.keys[ver]
	k.mu.RUnlock()
	if len(key) != 32 {
		return 0, nil, fmt.Errorf("crypto: missing key for version %d", ver)
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return 0, nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return 0, nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return 0, nil, err
	}
	aad := make([]byte, 4)
	binary.BigEndian.PutUint32(aad, uint32(ver))

	sealed := gcm.Seal(nil, nonce, plaintext, aad)
	out := make([]byte, 4+len(nonce)+len(sealed))
	copy(out[:4], aad)
	copy(out[4:4+len(nonce)], nonce)
	copy(out[4+len(nonce):], sealed)
	return ver, out, nil
}

// Decrypt 按密文头部 version 或显式 version 双解（C2）。
func (k *Keyring) Decrypt(version int, ciphertext []byte) ([]byte, error) {
	if len(ciphertext) < 4+12+16 {
		return nil, errors.New("crypto: ciphertext too short")
	}
	hdrVer := int(binary.BigEndian.Uint32(ciphertext[:4]))
	if version <= 0 {
		version = hdrVer
	}
	if hdrVer != version {
		return nil, fmt.Errorf("crypto: key version mismatch (row=%d, hdr=%d)", version, hdrVer)
	}
	k.mu.RLock()
	key := k.keys[version]
	k.mu.RUnlock()
	if len(key) != 32 {
		return nil, fmt.Errorf("crypto: unknown key version %d", version)
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonceSize := gcm.NonceSize()
	nonce := ciphertext[4 : 4+nonceSize]
	sealed := ciphertext[4+nonceSize:]
	plain, err := gcm.Open(nil, nonce, sealed, ciphertext[:4])
	if err != nil {
		return nil, errors.New("crypto: decrypt failed")
	}
	return plain, nil
}

// VerifyWritable 在开始 Master Key 轮换前确认持久化目录与路径可原子重写（避免半途炸库）。
func (k *Keyring) VerifyWritable() error {
	k.mu.RLock()
	p := k.persistPath
	k.mu.RUnlock()
	if p == "" {
		return nil
	}
	dir := filepath.Dir(p)
	f, err := os.CreateTemp(dir, ".master-key-check-*")
	if err != nil {
		return fmt.Errorf("crypto: keyring dir %q not writable: %w", dir, err)
	}
	tmpName := f.Name()
	_ = f.Close()
	_ = os.Remove(tmpName)
	return nil
}

// BeginRotation 生成新版本密钥并保持旧版本可读（支持新旧双解）。
func (k *Keyring) BeginRotation() (int, error) {
	if err := k.VerifyWritable(); err != nil {
		return 0, err
	}
	newKey := make([]byte, 32)
	if _, err := rand.Read(newKey); err != nil {
		return 0, err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	maxVer := k.activeVersion
	for v := range k.keys {
		if v > maxVer {
			maxVer = v
		}
	}
	newVer := maxVer + 1
	k.keys[newVer] = newKey
	k.pendingVer = newVer
	return newVer, nil
}

// CommitRotation 切换主版本并原子持久化 keyring JSON。
func (k *Keyring) CommitRotation(newVersion int) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if _, ok := k.keys[newVersion]; !ok {
		return fmt.Errorf("crypto: cannot commit unknown version %d", newVersion)
	}
	if k.persistPath != "" {
		kf := keyringFile{
			ActiveVersion: newVersion,
			Keys:          make(map[string]string, len(k.keys)),
		}
		for v, kb := range k.keys {
			kf.Keys[strconv.Itoa(v)] = hex.EncodeToString(kb)
		}
		data, err := json.MarshalIndent(kf, "", "  ")
		if err != nil {
			return err
		}
		tmp := k.persistPath + ".tmp"
		if err := os.WriteFile(tmp, data, 0400); err != nil {
			return fmt.Errorf("crypto: persist keyring write failed: %w", err)
		}
		if err := os.Rename(tmp, k.persistPath); err != nil {
			_ = os.Remove(tmp)
			return fmt.Errorf("crypto: persist keyring rename failed: %w", err)
		}
	}
	k.activeVersion = newVersion
	k.pendingVer = 0
	return nil
}

// DeriveSessionSecret 从主密钥派生独立会话 HMAC 密钥（不直接暴露主密钥）。
func (k *Keyring) DeriveSessionSecret() []byte {
	k.mu.RLock()
	key := k.keys[k.activeVersion]
	k.mu.RUnlock()
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("relay-gateway:session-hmac:v1"))
	return mac.Sum(nil)
}

// ---------------------------------------------------------------------------
// PasswordHasher (bcrypt)
// ---------------------------------------------------------------------------

type BcryptHasher struct {
	Cost int
}

func NewBcryptHasher() *BcryptHasher { return &BcryptHasher{Cost: bcrypt.DefaultCost} }

func (h *BcryptHasher) Hash(password string) (string, error) {
	cost := h.Cost
	if cost <= 0 {
		cost = bcrypt.DefaultCost
	}
	b, err := bcrypt.GenerateFromPassword([]byte(password), cost)
	return string(b), err
}

func (h *BcryptHasher) Compare(hash, password string) error {
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password))
}

// ---------------------------------------------------------------------------
// SessionSigner (HMAC-SHA256 stateless cookie bound to token_version for C1)
// ---------------------------------------------------------------------------

type SessionSigner struct {
	secret []byte
}

func NewSessionSigner(secret []byte) *SessionSigner {
	cp := make([]byte, len(secret))
	copy(cp, secret)
	return &SessionSigner{secret: cp}
}

func (s *SessionSigner) Sign(claims ports.SessionClaims) (string, error) {
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	p64 := base64.RawURLEncoding.EncodeToString(payload)
	sig := s.mac([]byte(p64))
	return p64 + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func (s *SessionSigner) Verify(token string) (ports.SessionClaims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return ports.SessionClaims{}, errors.New("invalid session token")
	}
	gotSig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ports.SessionClaims{}, errors.New("invalid session signature")
	}
	wantSig := s.mac([]byte(parts[0]))
	if !hmac.Equal(gotSig, wantSig) {
		return ports.SessionClaims{}, errors.New("session signature mismatch")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return ports.SessionClaims{}, errors.New("invalid session payload")
	}
	var c ports.SessionClaims
	if err := json.Unmarshal(payload, &c); err != nil {
		return ports.SessionClaims{}, errors.New("invalid session claims")
	}
	if time.Now().UTC().Unix() > c.ExpiresAt {
		return ports.SessionClaims{}, errors.New("session expired")
	}
	return c, nil
}

func (s *SessionSigner) mac(data []byte) []byte {
	m := hmac.New(sha256.New, s.secret)
	m.Write(data)
	return m.Sum(nil)
}

// ---------------------------------------------------------------------------
// IDGenerator
// ---------------------------------------------------------------------------

type CryptoIDGen struct{}

func NewIDGenerator() CryptoIDGen { return CryptoIDGen{} }

func (CryptoIDGen) NewID() (requestid.ID, error) { return requestid.Generate() }
