package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Sesame-Disk/sesamefs/internal/db"
	gocql "github.com/apache/cassandra-gocql-driver/v2"
)

// ErrPendingLoginNotFound means that no such login is in progress: it never was,
// it expired, or it was already claimed.
var ErrPendingLoginNotFound = errors.New("pending login not found")

// PendingLogins keeps logins in progress. The requests of one login can reach
// different backends, in different regions, so the state cannot live in a process.
// secret is a random value that the client holds and sends in URLs.
type PendingLogins interface {
	// Start records a login.
	Start(secret string, request []byte) error
	// Claim returns the request to one caller only, whatever backend it uses.
	Claim(secret string) ([]byte, error)
	// Complete records the result of a login that is in progress.
	Complete(secret string, result []byte) error
	// Result returns the result, or nil while there is none. It can be read again.
	Result(secret string) ([]byte, error)
}

// NewPendingLogins returns the store for one kind of login. serverKey is a secret
// of the servers, the same in every region. Without a database it keeps the logins
// in this process, for tests.
func NewPendingLogins(database *db.DB, kind string, ttl time.Duration, serverKey string) PendingLogins {
	if database == nil {
		return &memoryPendingLogins{ttl: ttl, logins: map[string]*memoryPendingLogin{}}
	}
	return &cassandraPendingLogins{session: database.Session(), kind: kind, ttlSeconds: int(ttl.Seconds()), serverKey: serverKey}
}

// cassandraPendingLogins writes at QUORUM and reads at QUORUM before it decides
// anything, so a login that started in one region is always found in another. Both
// need a majority of all the replicas: one region may be down.
//
// Each column has one kind of writer, so clocks that disagree between regions
// cannot make one write hide another.
type cassandraPendingLogins struct {
	session    *gocql.Session
	kind       string
	ttlSeconds int
	serverKey  string
}

func (p *cassandraPendingLogins) Start(secret string, request []byte) error {
	sealed, err := p.seal(secret, "request", request)
	if err != nil {
		return err
	}
	return p.session.Query(`INSERT INTO pending_logins (key_hash, request) VALUES (?, ?) USING TTL ?`,
		p.keyHash(secret), sealed, p.ttlSeconds).Consistency(gocql.Quorum).Exec()
}

func (p *cassandraPendingLogins) Claim(secret string) ([]byte, error) {
	request, err := p.request(secret)
	if err != nil {
		return nil, err
	}
	// The claim expires after the request, which was written before it.
	applied, err := p.session.Query(`UPDATE pending_logins USING TTL ? SET claimed = true WHERE key_hash = ? IF claimed = null`,
		p.ttlSeconds, p.keyHash(secret)).
		Consistency(gocql.Quorum).SerialConsistency(gocql.Serial).
		MapScanCAS(map[string]interface{}{})
	if err != nil {
		return nil, err
	}
	if !applied {
		return nil, ErrPendingLoginNotFound
	}
	return request, nil
}

func (p *cassandraPendingLogins) Complete(secret string, result []byte) error {
	if _, err := p.request(secret); err != nil {
		return err
	}
	sealed, err := p.seal(secret, "result", result)
	if err != nil {
		return err
	}
	return p.session.Query(`UPDATE pending_logins USING TTL ? SET result = ? WHERE key_hash = ?`,
		p.ttlSeconds, sealed, p.keyHash(secret)).Consistency(gocql.Quorum).Exec()
}

// Result reads in this region only. Clients poll, so a result that has not arrived
// yet is found by a later poll.
func (p *cassandraPendingLogins) Result(secret string) ([]byte, error) {
	var sealed []byte
	err := p.session.Query(`SELECT result FROM pending_logins WHERE key_hash = ?`, p.keyHash(secret)).Scan(&sealed)
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, ErrPendingLoginNotFound
	}
	if err != nil || len(sealed) == 0 {
		return nil, err
	}
	return p.open(secret, "result", sealed)
}

func (p *cassandraPendingLogins) request(secret string) ([]byte, error) {
	var sealed []byte
	err := p.session.Query(`SELECT request FROM pending_logins WHERE key_hash = ?`, p.keyHash(secret)).
		Consistency(gocql.Quorum).Scan(&sealed)
	if errors.Is(err, gocql.ErrNotFound) || (err == nil && len(sealed) == 0) {
		return nil, ErrPendingLoginNotFound
	}
	if err != nil {
		return nil, err
	}
	return p.open(secret, "request", sealed)
}

func (p *cassandraPendingLogins) keyHash(secret string) string {
	sum := sha256.Sum256([]byte(p.kind + ":" + secret))
	return hex.EncodeToString(sum[:])
}

// The result of a desktop login is an API token that lasts for months, and sessions
// store only its hash. Sealing keeps the database, and its backups, from holding it.
// The secret travels in URLs, which proxies log, so the key also needs serverKey.
func (p *cassandraPendingLogins) aead(secret string) (cipher.AEAD, error) {
	key, err := hkdf.Key(sha256.New, []byte(secret), []byte(p.serverKey), "sesamefs pending login "+p.kind, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (p *cassandraPendingLogins) seal(secret, column string, plain []byte) ([]byte, error) {
	aead, err := p.aead(secret)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return aead.Seal(nonce, nonce, plain, []byte(column)), nil
}

func (p *cassandraPendingLogins) open(secret, column string, sealed []byte) ([]byte, error) {
	aead, err := p.aead(secret)
	if err != nil {
		return nil, err
	}
	if len(sealed) < aead.NonceSize() {
		return nil, fmt.Errorf("pending login %s is truncated", column)
	}
	return aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], []byte(column))
}

type memoryPendingLogin struct {
	request, result []byte
	expires         time.Time
}

type memoryPendingLogins struct {
	mu     sync.Mutex
	ttl    time.Duration
	logins map[string]*memoryPendingLogin
}

func (p *memoryPendingLogins) Start(secret string, request []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for key, login := range p.logins {
		if now.After(login.expires) {
			delete(p.logins, key)
		}
	}
	p.logins[secret] = &memoryPendingLogin{request: request, expires: now.Add(p.ttl)}
	return nil
}

func (p *memoryPendingLogins) find(secret string) (*memoryPendingLogin, error) {
	login := p.logins[secret]
	if login == nil || time.Now().After(login.expires) {
		return nil, ErrPendingLoginNotFound
	}
	return login, nil
}

func (p *memoryPendingLogins) Claim(secret string) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	login, err := p.find(secret)
	if err != nil {
		return nil, err
	}
	delete(p.logins, secret)
	return login.request, nil
}

func (p *memoryPendingLogins) Complete(secret string, result []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	login, err := p.find(secret)
	if err != nil {
		return err
	}
	login.result = result
	return nil
}

func (p *memoryPendingLogins) Result(secret string) ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	login, err := p.find(secret)
	if err != nil {
		return nil, err
	}
	return login.result, nil
}
