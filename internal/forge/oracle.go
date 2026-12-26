package forge

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
)

type oracleKey struct {
	request map[string]string
	private string
}

// oracleKey creates the key that alone can use Oracle's token. Oracle verifies a second GitHub token itself.
func (c *Client) oracleKey(ctx context.Context) (oracleKey, error) {
	const label = "Oracle key"
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return oracleKey{}, denied(label, "cannot be created")
	}
	public, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return oracleKey{}, denied(label, "cannot be encoded")
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return oracleKey{}, denied(label, "cannot be encoded")
	}
	text := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private}))
	c.Mask(text)
	token, err := c.Identity(ctx, "oracle")
	if err != nil {
		return oracleKey{}, err
	}
	return oracleKey{map[string]string{"subject_token": token, "public_key": base64.StdEncoding.EncodeToString(public)}, text}, nil
}
