package main

import (
	"context"

	"google.golang.org/protobuf/proto"

	"github.com/thec1oud/dql/cmd/dql/internal/config"
	"github.com/thec1oud/dql/core/diagnostics"
	"github.com/thec1oud/dql/core/types"
	"github.com/thec1oud/dql/plugin"
	irv1 "github.com/thec1oud/dql/proto/dql/ir/v1"
	"github.com/thec1oud/dql/typeplugins/citext"
)

// CodeTypePluginFailed: a type plugin could not be found, refused the
// bundle, or failed (§8.3).
const CodeTypePluginFailed = "type-plugin-failed"

// typePlugins are the shipped type plugins, by name.
var typePlugins = map[string]func() plugin.Plugin{
	citext.Name: func() plugin.Plugin { return citext.New() },
}

// typeLayer returns the function that runs the type plugins of c, in the
// order types: lists them, on the assembled catalogs (§8.3), or nil when c
// lists none.
func typeLayer(ctx context.Context, c *config.Config) func(*irv1.Bundle) ([]types.Declared, []*irv1.Diagnostic) {
	if len(c.Types) == 0 {
		return nil
	}
	return func(b *irv1.Bundle) ([]types.Declared, []*irv1.Diagnostic) {
		var declared []types.Declared
		var ds []*irv1.Diagnostic
		for i, p := range c.Types {
			d, pds, err := runTypePlugin(ctx, c, p, b)
			ds = append(ds, pds...)
			if err != nil {
				ds = append(ds, diagnostics.Errorf(CodeTypePluginFailed, nil, "types[%d] (%s): %v", i, p.Plugin, err))
				continue
			}
			declared = append(declared, d)
		}
		return declared, ds
	}
}

// runTypePlugin invokes one type plugin on a copy of b, so that it cannot
// change the bundle, and returns its declarations, under its dql.yaml name
// and its handshake's version, with its diagnostics. The core keeps nothing
// else of its result.
func runTypePlugin(ctx context.Context, c *config.Config, p config.TypePlugin, b *irv1.Bundle) (types.Declared, []*irv1.Diagnostic, error) {
	builtins := map[string]plugin.Plugin{}
	if build, ok := typePlugins[p.Plugin]; ok {
		builtins[p.Plugin] = build()
	}
	t, err := plugin.Locate(p.Plugin, c.Resolve(p.Path), builtins)
	if err != nil {
		return types.Declared{}, nil, err
	}
	t.Dir = c.Dir()
	// The plugin reads the catalogs, so it must know every feature they use.
	hello := &irv1.CoreHello{IrVersion: b.GetVersion(), RequiredFeatures: types.RequiredFeatures(b)}
	client, err := plugin.Open(ctx, t, hello, irv1.PluginKind_PLUGIN_KIND_TYPE)
	if err != nil {
		return types.Declared{}, nil, err
	}
	res, err := client.Invoke(ctx, &irv1.Invoke{Bundle: proto.Clone(b).(*irv1.Bundle), Settings: p.Settings})
	if cerr := client.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return types.Declared{}, nil, err
	}
	version := client.Handshake().GetPlugin().GetVersion()
	return types.Declared{Plugin: p.Plugin, Version: version, Semantics: res.GetBundle().GetTypeSemantics()}, res.GetDiagnostics(), nil
}
