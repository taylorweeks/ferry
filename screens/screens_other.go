//go:build !windows

package screens

import "errors"

var errWindowsOnly = errors.New("screens need Windows")

func List() []Screen         { return []Screen{} }
func Ready() bool            { return false }
func Add() (string, error)   { return "", errWindowsOnly }
func Remove() error          { return nil }
func InstallDriver() error   { return errWindowsOnly }
func UninstallDriver() error { return errWindowsOnly }
