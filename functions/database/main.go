// Package main implements a Composition Function.
package main

import (
	"context"
	"os/signal"
	"syscall"

	"github.com/alecthomas/kong"
	"github.com/crossplane/function-sdk-go"
	"github.com/entigolabs/function-base/base"
	"github.com/entigolabs/platform-apis/conversion"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
)

type CLI struct {
	base.CLI

	// The same image runs the PostgreSQLUser and PostgreSQLDatabase conversion webhook, as its own
	// Deployment, so that the webhook always matches the function's API types.
	Conversion bool `help:"Serve the CRD conversion webhook instead of the function."`
	// 9443 is among the ports EKS admits from its control plane to nodes; others time out there.
	ConversionAddress string `help:"Address at which to serve conversions." default:":9443"`
	ConversionSecret  string `help:"Secret holding the webhook's CA and serving certificate." default:"platform-apis-conversion-tls"`
	ConversionCA      string `help:"ConfigMap the webhook publishes its CA in." default:"platform-apis-conversion-ca"`
	ConversionService string `help:"Service the API server calls the webhook through." default:"platform-apis-conversion"`
	PodNamespace      string `help:"Namespace of the webhook's Secret and Service." env:"POD_NAMESPACE"`
}

// Run this Function.
func (c *CLI) Run() error {
	if c.Conversion {
		return c.runConversion()
	}
	return c.CLI.Run(&GroupImpl{})
}

func (c *CLI) runConversion() error {
	log, err := function.NewLogger(c.Debug)
	if err != nil {
		return err
	}
	cfg, err := config.GetConfig()
	if err != nil {
		return err
	}
	kube, err := client.New(cfg, client.Options{})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return (&conversion.Server{
		Log:         log,
		Kube:        kube,
		Namespace:   c.PodNamespace,
		SecretName:  c.ConversionSecret,
		ConfigMap:   c.ConversionCA,
		ServiceName: c.ConversionService,
		Address:     c.ConversionAddress,
	}).Run(ctx)
}

func main() {
	cli := &CLI{}
	ctx := kong.Parse(cli, kong.Description("Entigo Database Composition Function."))
	ctx.FatalIfErrorf(ctx.Run())
}
