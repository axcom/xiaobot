package miservice

import (
    "encoding/json"
    "os"
)

type SidToken struct {
    Ssecurity    string `json:"ssecurity"`
    ServiceToken string `json:"service_token"`
    // Nonce 与 Ssecurity 配对，用于静默续期时重算 clientSign
    Nonce        int64  `json:"nonce,omitempty"`
}

type Tokens struct {
    UserName  string              `json:"user_name"`
    DeviceId  string              `json:"device_id"`
    UserId    string              `json:"user_id"`
    PassToken string              `json:"pass_token"`
    // 以下字段与 mijia-api 的 auth.json 对应，用于模拟米家 App 的设备指纹
    CUserID   string              `json:"c_user_id,omitempty"`
    UA        string              `json:"ua,omitempty"`
    PassO     string              `json:"pass_o,omitempty"`
    Locale    string              `json:"locale,omitempty"`
    Sids      map[string]SidToken `json:"sids"`
}

func NewTokens() *Tokens {
    return &Tokens{
        Sids: make(map[string]SidToken),
    }
}

type TokenStore interface {
    LoadToken() (*Tokens, error)
    SaveToken(tokens *Tokens) error
}

type FileTokenStore struct {
    tokenPath string
}

func NewTokenStore(tokenPath string) *FileTokenStore {
    return &FileTokenStore{tokenPath: tokenPath}
}

func (mts *FileTokenStore) LoadToken() (*Tokens, error) {
    var tokens Tokens
    if _, err := os.Stat(mts.tokenPath); os.IsNotExist(err) {
        return nil, err
    }
    data, err := os.ReadFile(mts.tokenPath)
    if err != nil {
        return nil, err
    }
    err = json.Unmarshal(data, &tokens)
    return &tokens, err
}

func (mts *FileTokenStore) SaveToken(tokens *Tokens) error {
    var err error
    if tokens != nil {
        data, err := json.MarshalIndent(tokens, "", "  ")
        if err != nil {
            return err
        }
        err = os.WriteFile(mts.tokenPath, data, 0644)
        if err != nil {
            return err
        }
    } else {
        err = os.Remove(mts.tokenPath)
        if os.IsNotExist(err) {
            err = nil
        }
    }
    return err
}

type DummyTokenStore struct {
    tokens *Tokens
}

func (d *DummyTokenStore) LoadToken() (*Tokens, error) {
    return d.tokens, nil
}

func (d *DummyTokenStore) SaveToken(tokens *Tokens) error {
    d.tokens = tokens
    return nil
}
