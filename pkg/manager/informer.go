package manager

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

type InformerOptions struct {
	RestConfig         *rest.Config
	SchemeClient       SchemeClient
	Objects            []SchemeObject
	Namespace          string
	MetricsBindAddress string
	EventHandler       handler.EventHandler
	Reconciler         reconcile.Reconciler
	MetadataOnly       bool
	OnChange           func()
}

type InformerCache struct {
	Mgr          ctrl.Manager
	Client       client.Client
	Objects      []SchemeObject
	MetadataOnly bool
}

func NewInformerCache(ctx context.Context, opt InformerOptions) (*InformerCache, error) {
	if opt.SchemeClient == nil {
		return nil, fmt.Errorf("scheme client is required")
	}
	if opt.RestConfig == nil {
		return nil, fmt.Errorf("rest config is required")
	}
	if len(opt.Objects) == 0 {
		return nil, fmt.Errorf("no objects to watch")
	}
	if opt.EventHandler == nil {
		return nil, fmt.Errorf("event handler is required")
	}

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	if err := opt.SchemeClient.AddToScheme(ctx, scheme); err != nil {
		return nil, err
	}
	mgr, err := ctrl.NewManager(opt.RestConfig, ctrl.Options{
		Scheme:             scheme,
		Namespace:          opt.Namespace,
		MetricsBindAddress: opt.MetricsBindAddress,
	})
	if err != nil {
		return nil, err
	}

	reconciler := opt.Reconciler
	if reconciler == nil {
		reconciler = reconcile.Func(func(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
			return reconcile.Result{}, nil
		})
	}
	if opt.OnChange != nil {
		inner := reconciler
		reconciler = reconcile.Func(func(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
			opt.OnChange()
			return inner.Reconcile(ctx, req)
		})
	}

	var b *builder.Builder
	if opt.MetadataOnly {
		b = ctrl.NewControllerManagedBy(mgr).For(opt.Objects[0].Object, builder.OnlyMetadata)
		for i, obj := range opt.Objects {
			if i == 0 {
				continue
			}
			b = b.Watches(&source.Kind{Type: obj.Object}, opt.EventHandler, builder.OnlyMetadata)
		}
	} else {
		b = ctrl.NewControllerManagedBy(mgr).For(&corev1.Namespace{})
		for _, obj := range opt.Objects {
			b = b.Watches(&source.Kind{Type: obj.Object}, opt.EventHandler)
		}
	}
	if err := b.Complete(reconciler); err != nil {
		return nil, err
	}
	return &InformerCache{
		Mgr:          mgr,
		Client:       mgr.GetClient(),
		Objects:      opt.Objects,
		MetadataOnly: opt.MetadataOnly,
	}, nil
}

func (c *InformerCache) Start(ctx context.Context) error {
	go c.Mgr.Start(ctx)
	if ok := c.Mgr.GetCache().WaitForCacheSync(ctx); ok {
		return nil
	}
	return fmt.Errorf("cache not sync")
}
