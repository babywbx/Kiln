package auth

import (
	"errors"

	"golang.org/x/crypto/bcrypt"
)

var (
	errEmptyPassword = errors.New("empty password")
	errEmptyHash     = errors.New("empty password hash")
)

func HashPassword(plain string) (string, error) {
	return hashPasswordWithCost(plain, bcrypt.DefaultCost)
}

func hashPasswordWithCost(plain string, cost int) (string, error) {
	if plain == "" {
		return "", errEmptyPassword
	}
	if cost <= 0 {
		cost = bcrypt.DefaultCost
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(plain), cost)
	if err != nil {
		return "", err
	}
	return string(hash), nil
}

func VerifyPassword(hash, plain string) error {
	if hash == "" {
		return errEmptyHash
	}
	if plain == "" {
		return errEmptyPassword
	}
	return bcrypt.CompareHashAndPassword([]byte(hash), []byte(plain))
}
