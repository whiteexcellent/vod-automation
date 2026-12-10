//go:build !linux

package securestore

import "context"

// File-backed Linux credential storage is deliberately unavailable on other
// operating systems; existing platform-native stores remain independent.
func Open(Config) (*Store, error)                   { return nil, ErrUnsupported }
func GenerateKeyFile(string) error                  { return ErrUnsupported }
func (*Store) Load(context.Context) ([]byte, error) { return nil, ErrUnsupported }
func (*Store) Save(context.Context, []byte) error   { return ErrUnsupported }
func (*Store) Delete(context.Context) error         { return ErrUnsupported }
