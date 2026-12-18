package k8s

import (
	"context"
	"encoding/json"
	"maps"

	"github.com/pkg/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// PatchAnnotations merge-patches the given annotations on the stored obj, removing those with a nil value.
func PatchAnnotations(ctx context.Context, c client.Client, obj client.Object, annotations map[string]*string) error {
	if len(annotations) == 0 {
		return nil
	}

	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": annotations}})
	if err != nil {
		return errors.Wrap(err, "marshal annotations patch")
	}

	return c.Patch(ctx, obj.DeepCopyObject().(client.Object), client.RawPatch(types.MergePatchType, patch))
}

// AnnotateObject adds the specified annotations to the object
func AnnotateObject(ctx context.Context, c client.Client, obj client.Object, annotations map[string]string) error {
	o := obj.DeepCopyObject().(client.Object)

	err := c.Get(ctx, client.ObjectKeyFromObject(obj), o)
	if err != nil {
		return err
	}

	orig := o.DeepCopyObject().(client.Object)

	a := o.GetAnnotations()
	if a == nil {
		a = make(map[string]string)
	}

	maps.Copy(a, annotations)
	o.SetAnnotations(a)

	return c.Patch(ctx, o, client.MergeFrom(orig))
}

// DeannotateObject removes the specified annotation from the object
func DeannotateObject(ctx context.Context, c client.Client, obj client.Object, annotation string) error {
	o := obj.DeepCopyObject().(client.Object)

	err := c.Get(ctx, client.ObjectKeyFromObject(obj), o)
	if err != nil {
		return err
	}

	orig := o.DeepCopyObject().(client.Object)

	a := o.GetAnnotations()
	if a == nil {
		a = make(map[string]string)
	}

	delete(a, annotation)
	o.SetAnnotations(a)

	return c.Patch(ctx, o, client.MergeFrom(orig))
}
