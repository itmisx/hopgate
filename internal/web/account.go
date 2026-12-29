package web

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/time/rate"

	"github.com/itmisx/hopgate/internal/cluster"
	"github.com/itmisx/hopgate/internal/store"
)

const (
	// DefaultUsername is the account of a fresh installation. Its password is
	// random and written to the log once. Every login with it asks for a new one,
	// which the user may skip.
	DefaultUsername = "admin"
	// formerPassword is what the account used to start with. Everybody knows it.
	formerPassword = "admin"

	minPasswordLen = 10
	maxPasswordLen = 72 // limit of bcrypt

	// firstAccount is the id of the account that has always been there. Others
	// have a random part, so that a name can be used again for somebody else
	// without giving them the recordings of the first.
	firstAccount = methodPassword
	oidcAccount  = methodOIDC + ":"

	// adminRole is the built-in role. It is stored as user.Admin and not by name, so
	// that single sign-on cannot hand it out by accident.
	adminRole = cluster.AdminRole
)

var bcryptCost = bcrypt.DefaultCost // lowered in tests

// user is somebody who can log in with a password or has logged in by single
// sign-on.
type user struct {
	ID       string   `json:"id"` // see session.account
	Name     string   `json:"name"`
	Admin    bool     `json:"admin,omitempty"`
	Roles    []string `json:"roles,omitempty"` // given in the console
	Disabled bool     `json:"disabled,omitempty"`

	Created   time.Time `json:"created,omitzero"`
	LastLogin time.Time `json:"last_login,omitzero"`

	// With a password:
	PasswordHash string `json:"password_hash,omitempty"`
	IsInitial    bool   `json:"initial_password,omitempty"` // not chosen by the user
	TOTPSecret   string `json:"totp_secret,omitempty"`      // base32; empty means 2FA is off

	// By single sign-on, as of the last login:
	OIDCRoles   []string `json:"oidc_roles,omitempty"`   // at the provider
	MappedRoles []string `json:"mapped_roles,omitempty"` // what they stand for here
	OIDCAdmin   bool     `json:"oidc_admin,omitempty"`   // because of the settings
}

func (u *user) oidc() bool { return strings.HasPrefix(u.ID, oidcAccount) }

// oidcID tells users of different providers apart, who may have the same
// subject. An issuer contains no spaces.
func oidcID(issuer, subject string) string { return oidcAccount + issuer + " " + subject }

// current tells whether single sign-on still uses the provider of this user.
func (us *users) current(u *user) bool {
	issuer := us.issuer()
	return issuer != "" && strings.HasPrefix(u.ID, oidcID(issuer, ""))
}

func (u *user) isAdmin() bool { return u.Admin || u.OIDCAdmin }

// allRoles are those that give permissions.
func (u *user) allRoles() []string { return slices.Concat(u.Roles, u.MappedRoles) }

// role is a name that services can be limited to, and what its users may do.
type role struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	// Permissions are missing in roles from before there were any, see allows.
	Permissions []permission `json:"permissions,omitempty"`
}

type userState struct {
	Users []*user `json:"users"`
	Roles []role  `json:"roles"`
}

func (st *userState) user(id string) *user {
	if i := slices.IndexFunc(st.Users, func(u *user) bool { return u.ID == id }); i >= 0 {
		return st.Users[i]
	}
	return nil
}

// named finds a user with a password.
func (st *userState) named(name string) *user {
	if i := slices.IndexFunc(st.Users, func(u *user) bool { return !u.oidc() && strings.EqualFold(u.Name, name) }); i >= 0 {
		return st.Users[i]
	}
	return nil
}

func (st *userState) hasRole(name string) bool {
	return slices.ContainsFunc(st.Roles, func(r role) bool { return r.Name == name })
}

// users are kept in the database.
type users struct {
	db       *store.Store
	password bool          // whether they can log in with one
	issuer   func() string // of the current single sign-on, may be empty
	dummy    []byte        // hash to compare with if there is no such user
	initial  string        // password that openUsers has given the default user, if any

	mu    sync.Mutex // held while changing them
	codes map[string]*codeUse
}

// codeUse is about the 2FA codes of one user.
type codeUse struct {
	lastStep int64         // latest TOTP time step used, so codes work only once
	wrong    *rate.Limiter // from whatever address
}

func openUsers(db *store.Store, password bool, issuer func() string) (*users, error) {
	us := &users{db: db, password: password, issuer: issuer, codes: map[string]*codeUse{}}
	var err error
	if us.dummy, err = bcrypt.GenerateFromPassword([]byte(rand.Text()), bcryptCost); err != nil {
		return nil, err
	}
	st, err := us.read()
	if err != nil {
		return nil, err
	}
	if !password {
		return us, nil
	}
	if !slices.ContainsFunc(st.Users, func(u *user) bool { return !u.oidc() }) {
		us.initial, err = ResetAccount(db)
		return us, err
	}
	if u := st.named(DefaultUsername); u != nil && bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(formerPassword)) == nil {
		us.initial = randomPassword()
		hash, err := bcrypt.GenerateFromPassword([]byte(us.initial), bcryptCost)
		if err != nil {
			return nil, err
		}
		return us, us.changeUser(u.ID, func(_ *userState, u *user) error {
			u.PasswordHash, u.IsInitial = string(hash), true
			return nil
		})
	}
	return us, nil
}

// ResetAccount lets the default user log in with a new password, which it
// returns, as an administrator without 2FA. Other users stay.
func ResetAccount(db *store.Store) (password string, err error) {
	password = randomPassword()
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcryptCost)
	if err != nil {
		return "", err
	}
	return password, (&users{db: db}).change(func(st *userState) error {
		u := st.named(DefaultUsername)
		if u == nil {
			u = &user{ID: firstAccount, Name: DefaultUsername, Created: time.Now()}
			if st.user(u.ID) != nil {
				u.ID += ":" + rand.Text()
			}
			st.Users = append(st.Users, u)
		}
		u.PasswordHash, u.IsInitial, u.TOTPSecret = string(hash), true, ""
		u.Admin, u.Disabled = true, false
		return nil
	})
}

func randomPassword() string { return rand.Text()[:16] }

// read always goes to the database, so that a reset on the command line applies to
// a running server.
func (us *users) read() (*userState, error) {
	b, err := us.db.Get(store.Users)
	if err != nil {
		return nil, err
	}
	return us.parse(b)
}

func (us *users) parse(b []byte) (*userState, error) {
	st := &userState{}
	if b == nil {
		var err error
		if st, err = us.readOld(); err != nil {
			return nil, err
		}
	} else if err := json.Unmarshal(b, st); err != nil {
		return nil, fmt.Errorf("%s: %w", store.Users, err)
	}
	for i, r := range builtinRoles {
		if !st.hasRole(r.Name) {
			st.Roles = slices.Insert(st.Roles, min(i, len(st.Roles)), r)
		}
	}
	return st, nil
}

func (us *users) permissions(u *user) []permission {
	st, err := us.read()
	if err != nil {
		return nil
	}
	return st.permissions(u)
}

// readOld is for the time when there was only one account.
func (us *users) readOld() (*userState, error) {
	b, err := us.db.Get(store.OldAccount)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return &userState{}, nil
	}
	var old struct {
		Username     string `json:"username"`
		PasswordHash string `json:"password_hash"`
		TOTPSecret   string `json:"totp_secret"`
	}
	if err := json.Unmarshal(b, &old); err != nil {
		return nil, fmt.Errorf("%s: %w", store.OldAccount, err)
	}
	return &userState{Users: []*user{{
		ID: firstAccount, Name: old.Username, Admin: true,
		PasswordHash: old.PasswordHash, TOTPSecret: old.TOTPSecret,
	}}}, nil
}

// change saves what f does, unless f fails.
func (us *users) change(f func(st *userState) error) error {
	us.mu.Lock()
	defer us.mu.Unlock()
	return us.db.Update(store.Users, func(b []byte) ([]byte, error) {
		st, err := us.parse(b)
		if err != nil {
			return nil, err
		}
		if err := f(st); err != nil {
			return nil, err
		}
		return json.MarshalIndent(st, "", "  ")
	})
}

// changeUser is change for one user.
func (us *users) changeUser(id string, f func(st *userState, u *user) error) error {
	return us.change(func(st *userState) error {
		u := st.user(id)
		if u == nil {
			return errNoUser
		}
		return f(st, u)
	})
}

func (us *users) get(id string) (*user, error) {
	st, err := us.read()
	if err != nil {
		return nil, err
	}
	if u := st.user(id); u != nil {
		return u, nil
	}
	return nil, errNoUser
}

// hasAdmin tells whether anybody is left who can log in and manage users.
func (us *users) hasAdmin(st *userState) bool {
	return slices.ContainsFunc(st.Users, func(u *user) bool {
		return !u.Disabled && u.isAdmin() && (us.current(u) || !u.oidc() && us.password)
	})
}

var (
	errBadLogin    = errors.New("用户名或密码错误")
	errBadPassword = errors.New("密码错误")
	errNeedCode    = errors.New("请输入两步验证码")
	errBadCode     = errors.New("验证码错误或已使用")
	errManyCodes   = errors.New("验证码错误次数过多，请稍后再试")
	errDisabled    = errors.New("账号已停用，请联系管理员")
	errNoUser      = errors.New("用户不存在，可能已被删除")
)

// login returns the user also with errDisabled, as the password was right.
func (us *users) login(username, password, code string) (*user, error) {
	st, err := us.read()
	if err != nil {
		return nil, err
	}
	// Always run bcrypt so timing doesn't reveal whether the name was right.
	u, hash := st.named(username), us.dummy
	if u != nil {
		hash = []byte(u.PasswordHash)
	}
	if bcrypt.CompareHashAndPassword(hash, []byte(password)) != nil || u == nil {
		return nil, errBadLogin
	}
	if u.Disabled {
		return u, errDisabled
	}
	if u.TOTPSecret != "" {
		if code == "" {
			return nil, errNeedCode
		}
		if err := us.checkCode(u.ID, u.TOTPSecret, code); err != nil {
			return nil, err
		}
	}
	return u, nil
}

// loggedIn saves when a user has logged in.
func (us *users) loggedIn(id string) error {
	return us.changeUser(id, func(_ *userState, u *user) error {
		u.LastLogin = time.Now()
		return nil
	})
}

// loginOIDC remembers a user of single sign-on, or refuses one who has been
// disabled. A failure to write it down is not a reason to refuse.
func (us *users) loginOIDC(id identity, mapped []string, admin bool) (u *user, saved, err error) {
	account := oidcID(id.issuer, id.subject)
	update := func(st *userState) error {
		if u = st.user(account); u == nil {
			u = &user{ID: account, Created: time.Now()}
			st.Users = append(st.Users, u)
		}
		if u.Disabled {
			return errDisabled
		}
		u.Name, u.LastLogin = id.name, time.Now()
		u.OIDCRoles, u.MappedRoles, u.OIDCAdmin = id.roles, mapped, admin
		return nil
	}
	saved = us.change(update)
	if errors.Is(saved, errDisabled) {
		return nil, nil, errDisabled
	}
	if u == nil { // the database cannot be read, so we don't know
		return nil, nil, saved
	}
	return u, saved, nil
}

// refuseOIDC notes that a user is no longer let in. The next login decides anew.
func (us *users) refuseOIDC(account string, roles []string) error {
	err := us.changeUser(account, func(_ *userState, u *user) error {
		u.OIDCRoles, u.MappedRoles, u.OIDCAdmin = roles, nil, false
		return nil
	})
	if errors.Is(err, errNoUser) {
		return nil
	}
	return err
}

func (us *users) checkCode(id, secret, code string) error {
	us.mu.Lock()
	defer us.mu.Unlock()
	return us.checkCodeLocked(id, secret, code)
}

func (us *users) checkCodeLocked(id, secret, code string) error {
	c := us.codes[id]
	if c == nil {
		// Only somebody with the password gets here. A day of guessing finds a
		// code with a chance of one in a thousand.
		c = &codeUse{wrong: rate.NewLimiter(rate.Every(5*time.Minute), 10)}
		us.codes[id] = c
	}
	if c.wrong.Tokens() < 1 {
		return errManyCodes
	}
	now := time.Now().Unix() / totpPeriod
	for step := now - 1; step <= now+1; step++ { // tolerate clock drift
		if step > c.lastStep && subtle.ConstantTimeCompare([]byte(code), []byte(totp(secret, step))) == 1 {
			c.lastStep = step
			return nil
		}
	}
	c.wrong.Allow()
	return errBadCode
}

// verified is changeUser for what users do to their own account.
func (us *users) verified(id, password string, f func(u *user) error) error {
	return us.changeUser(id, func(_ *userState, u *user) error {
		if bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password)) != nil {
			return errBadPassword
		}
		return f(u)
	})
}

// confirm checks once more that it is really the user, before something that
// a stolen login must not be enough for.
func (us *users) confirm(id, password, code string) error {
	u, err := us.get(id)
	switch {
	case err != nil:
		return err
	case bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password)) != nil:
		return errBadPassword
	case u.TOTPSecret == "":
		return nil
	case code == "":
		return errNeedCode
	}
	return us.checkCode(id, u.TOTPSecret, code)
}

func (us *users) changePassword(id, current, next string) error {
	return us.verified(id, current, func(u *user) error {
		if n := len(next); n < minPasswordLen || n > maxPasswordLen {
			return fmt.Errorf("新密码长度须为 %d 到 %d 个字符", minPasswordLen, maxPasswordLen)
		}
		if next == current {
			return errors.New("新密码不能与当前密码相同")
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(next), bcryptCost)
		u.PasswordHash, u.IsInitial = string(hash), false
		return err
	})
}

func (us *users) enableTOTP(id, password, secret, code string) error {
	return us.verified(id, password, func(u *user) error {
		if u.TOTPSecret != "" {
			return errors.New("两步验证已启用")
		}
		u.TOTPSecret = secret
		return us.checkCodeLocked(id, secret, code)
	})
}

func (us *users) disableTOTP(id, password, code string) error {
	return us.verified(id, password, func(u *user) error {
		if u.TOTPSecret == "" {
			return nil
		}
		secret := u.TOTPSecret
		u.TOTPSecret = ""
		return us.checkCodeLocked(id, secret, code)
	})
}

// TOTP as in RFC 6238 with the parameters all authenticator apps support.
const totpPeriod = 30

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

func newTOTPSecret() string {
	b := make([]byte, 20)
	_, _ = rand.Read(b)
	return b32.EncodeToString(b)
}

func totp(secret string, step int64) string {
	key, _ := b32.DecodeString(secret)
	h := hmac.New(sha1.New, key)
	_ = binary.Write(h, binary.BigEndian, step)
	sum := h.Sum(nil)
	n := binary.BigEndian.Uint32(sum[sum[len(sum)-1]&0xf:]) & 0x7fffffff
	return fmt.Sprintf("%06d", n%1000000)
}

func totpURI(secret, username, host string) string {
	const issuer = "HopGate"
	u := url.URL{Scheme: "otpauth", Host: "totp", Path: "/" + issuer + ":" + username + "@" + host}
	return u.String() + "?secret=" + secret + "&issuer=" + url.PathEscape(issuer)
}
