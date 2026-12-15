package kubernetes

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/zalando-incubator/kube-ingress-aws-controller/aws"
	corev1 "k8s.io/api/core/v1"
	apisv1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/tools/cache"
)

const resyncInterval = 1 * time.Minute

// PodInformer sends snapshots of the endpoints of selected Pods when they change.
func (a *Adapter) PodInformer(ctx context.Context, endpointChan chan<- []aws.CNIEndpoint) error {
	log.Infof("Watching for Pods with labelselector %s in namespace %s", a.cniPodLabelSelector, a.cniPodNamespace)
	factory := informers.NewSharedInformerFactoryWithOptions(a.clientset, resyncInterval, informers.WithNamespace(a.cniPodNamespace),
		informers.WithTweakListOptions(func(options *apisv1.ListOptions) { options.LabelSelector = a.cniPodLabelSelector }))

	pods := factory.Core().V1().Pods()
	informer := pods.Informer()
	// Events invalidate a snapshot; read the current cache rather than relying
	// on event contents (in particular, Delete may carry a tombstone).
	changed := make(chan struct{}, 1)
	invalidate := func(interface{}) {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
	if _, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    invalidate,
		UpdateFunc: func(_, pod interface{}) { invalidate(pod) },
		DeleteFunc: invalidate,
	}); err != nil {
		return fmt.Errorf("adding pod event handler: %w", err)
	}
	factory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), informer.HasSynced) {
		return ctx.Err()
	}

	var last []aws.CNIEndpoint
	for {
		list, err := pods.Lister().List(labels.Everything())
		if err != nil {
			return fmt.Errorf("listing pods from informer cache: %w", err)
		}
		endpoints := podEndpoints(list, a.cniTargetPortName)
		if last == nil || !slices.Equal(last, endpoints) {
			select {
			case endpointChan <- endpoints:
				last = endpoints
			case <-ctx.Done():
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
		}
	}
}

func podEndpoints(pods []*corev1.Pod, portName string) []aws.CNIEndpoint {
	endpoints := make([]aws.CNIEndpoint, 0, len(pods))
	for _, pod := range pods {
		if !isPodTerminating(pod) && isPodRunning(pod) {
			endpoints = append(endpoints, aws.CNIEndpoint{IP: pod.Status.PodIP, Port: namedTCPPort(pod, portName)})
		}
	}
	slices.SortFunc(endpoints, func(a, b aws.CNIEndpoint) int {
		if c := cmp.Compare(a.IP, b.IP); c != 0 {
			return c
		}
		return cmp.Compare(a.Port, b.Port)
	})
	return slices.Compact(endpoints)
}

func namedTCPPort(pod *corev1.Pod, name string) int32 {
	if name == "" {
		return 0
	}
	find := func(ports []corev1.ContainerPort) int32 {
		for _, port := range ports {
			if port.Name == name && (port.Protocol == corev1.ProtocolTCP || port.Protocol == "") && port.ContainerPort > 0 && port.ContainerPort <= 65535 {
				return port.ContainerPort
			}
		}
		return 0
	}
	for _, container := range pod.Spec.Containers {
		if port := find(container.Ports); port != 0 {
			return port
		}
	}
	for _, container := range pod.Spec.InitContainers {
		if container.RestartPolicy != nil && *container.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			if port := find(container.Ports); port != 0 {
				return port
			}
		}
	}
	return 0
}

// intermediate states à la kubectl https://github.com/kubernetes/kubernetes/blob/76cdb57ccfbfebc689fbce45f289add8a0562e07/pkg/printers/internalversion/printers.go#L839
func isPodTerminating(p *corev1.Pod) bool {
	return p.DeletionTimestamp != nil
}

func isPodRunning(p *corev1.Pod) bool {
	return len(p.Status.ContainerStatuses) > 0 &&
		p.Status.ContainerStatuses[0].State.Running != nil &&
		p.Status.PodIP != ""
}
