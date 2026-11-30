package reservation

import (
	"context"
	"fmt"
	"sort"
	"sync"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

// Store persists reservation records.
type Store interface {
	Create(ctx context.Context, r *Reservation) error
	Get(ctx context.Context, id string) (*Reservation, error)
	Update(ctx context.Context, r *Reservation) error
	List(ctx context.Context) ([]*Reservation, error)
	Delete(ctx context.Context, id string) error
}

// ErrNotFound is returned when a reservation id is unknown.
var ErrNotFound = fmt.Errorf("reservation not found")

// ConfigMapName is the ConfigMap name of a reservation id.
func ConfigMapName(id string) string { return "keti-reservation-" + id }

// ConfigMapStore keeps one labelled ConfigMap per reservation in a single namespace
// (the same pattern as the other closed-loop ConfigMap stores).
type ConfigMapStore struct {
	client    kubernetes.Interface
	namespace string
}

// NewConfigMapStore returns a ConfigMap-backed store in namespace.
func NewConfigMapStore(client kubernetes.Interface, namespace string) *ConfigMapStore {
	return &ConfigMapStore{client: client, namespace: namespace}
}

// Namespace returns the store namespace.
func (s *ConfigMapStore) Namespace() string { return s.namespace }

func (s *ConfigMapStore) encode(r *Reservation) (*corev1.ConfigMap, error) {
	r.APIVersion = APIVersion
	payload, err := marshalPayload(r)
	if err != nil {
		return nil, err
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: ConfigMapName(r.ID), Namespace: s.namespace, Labels: map[string]string{
			ConfigMapLabel: "true", StateLabel: string(r.State), NodeLabel: r.Node,
		}},
		Data: map[string]string{DataKey: string(payload)},
	}, nil
}

func decode(cm *corev1.ConfigMap) (*Reservation, error) {
	r, err := unmarshalPayload([]byte(cm.Data[DataKey]))
	if err != nil {
		return nil, fmt.Errorf("decode reservation %s: %w", cm.Name, err)
	}
	return r, nil
}

// Create stores a new reservation; an existing record with the same id is an error.
func (s *ConfigMapStore) Create(ctx context.Context, r *Reservation) error {
	if s == nil || s.client == nil {
		return fmt.Errorf("reservation store is not configured")
	}
	cm, err := s.encode(r)
	if err != nil {
		return err
	}
	_, err = s.client.CoreV1().ConfigMaps(s.namespace).Create(ctx, cm, metav1.CreateOptions{})
	return err
}

// Get returns the reservation or ErrNotFound.
func (s *ConfigMapStore) Get(ctx context.Context, id string) (*Reservation, error) {
	cm, err := s.client.CoreV1().ConfigMaps(s.namespace).Get(ctx, ConfigMapName(id), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return decode(cm)
}

// Update replaces the payload and labels (retry on conflict).
func (s *ConfigMapStore) Update(ctx context.Context, r *Reservation) error {
	desired, err := s.encode(r)
	if err != nil {
		return err
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := s.client.CoreV1().ConfigMaps(s.namespace).Get(ctx, desired.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		current.Labels = desired.Labels
		current.Data = desired.Data
		_, err = s.client.CoreV1().ConfigMaps(s.namespace).Update(ctx, current, metav1.UpdateOptions{})
		return err
	})
}

// List returns every labelled reservation (undecodable ConfigMaps are skipped).
func (s *ConfigMapStore) List(ctx context.Context) ([]*Reservation, error) {
	items, err := s.client.CoreV1().ConfigMaps(s.namespace).List(ctx, metav1.ListOptions{LabelSelector: ConfigMapLabel + "=true"})
	if err != nil {
		return nil, err
	}
	out := make([]*Reservation, 0, len(items.Items))
	for i := range items.Items {
		if items.Items[i].Labels[ConfigMapLabel] != "true" {
			continue
		}
		if r, err := decode(&items.Items[i]); err == nil {
			out = append(out, r)
		}
	}
	sortByCreated(out)
	return out, nil
}

// Delete removes a reservation record (missing is not an error).
func (s *ConfigMapStore) Delete(ctx context.Context, id string) error {
	err := s.client.CoreV1().ConfigMaps(s.namespace).Delete(ctx, ConfigMapName(id), metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// MemoryStore is the in-process store for tests and development mode.
type MemoryStore struct {
	mu    sync.Mutex
	items map[string]*Reservation
}

// NewMemoryStore returns an empty store.
func NewMemoryStore() *MemoryStore { return &MemoryStore{items: map[string]*Reservation{}} }

func (s *MemoryStore) Create(_ context.Context, r *Reservation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.items[r.ID]; ok {
		return fmt.Errorf("reservation %s already exists", r.ID)
	}
	c := r.clone()
	c.APIVersion = APIVersion
	s.items[r.ID] = c
	return nil
}

func (s *MemoryStore) Get(_ context.Context, id string) (*Reservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.items[id]
	if !ok {
		return nil, ErrNotFound
	}
	return r.clone(), nil
}

func (s *MemoryStore) Update(_ context.Context, r *Reservation) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.items[r.ID]; !ok {
		return ErrNotFound
	}
	s.items[r.ID] = r.clone()
	return nil
}

func (s *MemoryStore) List(_ context.Context) ([]*Reservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Reservation, 0, len(s.items))
	for _, r := range s.items {
		out = append(out, r.clone())
	}
	sortByCreated(out)
	return out, nil
}

func (s *MemoryStore) Delete(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.items, id)
	return nil
}

func sortByCreated(list []*Reservation) {
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].CreatedAt.Equal(list[j].CreatedAt) {
			return list[i].ID < list[j].ID
		}
		return list[i].CreatedAt.Before(list[j].CreatedAt)
	})
}
