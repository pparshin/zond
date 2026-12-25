package main

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/zond-app/zond/internal/updater"
)

func main() {
	if err := run(os.Args[1:], os.Getenv, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, getenv func(string) string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: zond-sign <keygen|pubkey|sign <file>|verify <file> <sigfile> [pubkey]>")
	}

	switch args[0] {
	case "keygen":
		pub, priv, err := updater.GenerateKeyPair()
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(stdout, "UPDATE_SIGNING_KEY=%s\nUPDATE_SIGNING_PUBLIC_KEY=%s\n", priv, pub)
		return err

	case "pubkey":
		priv, err := updater.ParsePrivateKey(getenv("UPDATE_SIGNING_KEY"))
		if err != nil {
			return fmt.Errorf("read UPDATE_SIGNING_KEY: %w", err)
		}
		pub, err := updater.PublicKeyBase64(priv)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(stdout, pub)
		return err

	case "sign":
		if len(args) != 2 {
			return errors.New("usage: zond-sign sign <file>")
		}
		priv, err := updater.ParsePrivateKey(getenv("UPDATE_SIGNING_KEY"))
		if err != nil {
			return fmt.Errorf("read UPDATE_SIGNING_KEY: %w", err)
		}
		payload, err := os.ReadFile(args[1])
		if err != nil {
			return fmt.Errorf("read %s: %w", args[1], err)
		}
		sig := updater.SignPayload(priv, payload)
		sigPath := args[1] + ".sig"
		if err := os.WriteFile(sigPath, sig, 0o644); err != nil {
			return fmt.Errorf("write %s: %w", sigPath, err)
		}
		pubB64, err := updater.PublicKeyBase64(priv)
		if err != nil {
			return err
		}
		pub, err := updater.ParsePublicKey(pubB64)
		if err != nil {
			return err
		}
		if err := updater.VerifySignature(pub, payload, sig); err != nil {
			return fmt.Errorf("self-verify signature: %w", err)
		}
		_, err = fmt.Fprintf(stdout, "Signed %s -> %s\n", args[1], sigPath)
		return err

	case "verify":
		if len(args) < 3 || len(args) > 4 {
			return errors.New("usage: zond-sign verify <file> <sigfile> [pubkey]")
		}
		pubRaw := getenv("UPDATE_SIGNING_PUBLIC_KEY")
		if len(args) == 4 {
			pubRaw = args[3]
		}
		pub, err := updater.ParsePublicKey(pubRaw)
		if err != nil {
			return fmt.Errorf("parse public key: %w", err)
		}
		payload, err := os.ReadFile(args[1])
		if err != nil {
			return fmt.Errorf("read %s: %w", args[1], err)
		}
		sig, err := os.ReadFile(args[2])
		if err != nil {
			return fmt.Errorf("read %s: %w", args[2], err)
		}
		if err := updater.VerifySignature(pub, payload, sig); err != nil {
			return err
		}
		_, err = fmt.Fprintf(stdout, "Verified %s\n", args[1])
		return err

	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}
