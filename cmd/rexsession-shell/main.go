// Command rexsession-shell is the login shell of panes on the rex-server. It binds the
// pane's Rex session to a RexSession, wakes its worker and attaches the pane to a
// persistent shell there.
package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"syscall"

	"github.com/go-logr/logr"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	rexv1alpha1 "github.com/rnakamine/rex-operator/api/v1alpha1"
	"github.com/rnakamine/rex-operator/internal/shell"
)

const namespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

func main() {
	// client-go logs to stderr, which is the pane: keep its noise out of the terminal.
	klog.SetLogger(logr.Discard())
	// Called with arguments ("-c cmd"), it is a program's shell, not a pane: behave like bash.
	if len(os.Args) > 1 {
		plain(os.Args[1:])
	}
	code, err := run()
	if err != nil {
		fmt.Fprintf(os.Stderr, "rexsession-shell: %v; starting a local shell\n", err)
		plain([]string{"-l"})
	}
	os.Exit(code)
}

func run() (int, error) {
	ctx := context.Background()
	block := os.Getenv("REX_BLOCK")
	if block == "" {
		return 0, fmt.Errorf("REX_BLOCK is not set, so this is not a Rex pane")
	}
	rexBin := os.Getenv("REX_BIN_DIR") + "/rex"
	if _, err := os.Stat(rexBin); err != nil {
		rexBin = "rex"
	}
	id, label, err := shell.RexSessionInfo(ctx, rexBin)
	if err != nil {
		return 0, err
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return 0, err
	}
	ns, err := os.ReadFile(namespaceFile)
	if err != nil {
		return 0, err
	}
	scheme := clientgoscheme.Scheme
	if err := rexv1alpha1.AddToScheme(scheme); err != nil {
		return 0, err
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return 0, err
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return 0, err
	}
	s := &shell.Shell{
		Client: c, Config: cfg, Clientset: cs, Namespace: strings.TrimSpace(string(ns)),
		SessionID: id, Label: label, Block: block, Rex: rexBin, In: os.Stdin, Out: os.Stdout,
	}
	return s.Run(ctx), nil
}

func plain(args []string) {
	err := syscall.Exec("/bin/bash", append([]string{"bash"}, args...), os.Environ())
	fmt.Fprintf(os.Stderr, "rexsession-shell: exec bash: %v\n", err)
	os.Exit(127)
}
