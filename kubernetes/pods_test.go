//go:build !race

package kubernetes

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zalando-incubator/kube-ingress-aws-controller/aws"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func runningPod(name, ip string, port int32) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "routing", Labels: map[string]string{"app": "router"}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "helper"},
			{Name: "router", Ports: []corev1.ContainerPort{{Name: "web", ContainerPort: port, Protocol: corev1.ProtocolTCP}}},
		}},
		Status: corev1.PodStatus{
			ContainerStatuses: []corev1.ContainerStatus{{State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}},
			PodIP:             ip,
		},
	}
}

func TestPodEndpoints(t *testing.T) {
	first := runningPod("first", "192.0.2.1", 8080)
	second := runningPod("second", "192.0.2.2", 8081)
	second.Spec.Containers[1].Ports[0].Protocol = "" // Kubernetes defaults to TCP.
	udp := runningPod("udp", "192.0.2.3", 8082)
	udp.Spec.Containers[1].Ports[0].Protocol = corev1.ProtocolUDP
	missing := runningPod("missing", "192.0.2.4", 8083)
	missing.Spec.Containers[1].Ports[0].Name = "other"
	terminating := runningPod("terminating", "192.0.2.5", 8080)
	now := metav1.Now()
	terminating.DeletionTimestamp = &now
	pending := runningPod("pending", "", 8080)
	pods := []*corev1.Pod{second, pending, udp, first, terminating, missing}
	require.Equal(t, []aws.CNIEndpoint{
		{IP: "192.0.2.1", Port: 8080}, {IP: "192.0.2.2", Port: 8081}, {IP: "192.0.2.3"}, {IP: "192.0.2.4"},
	}, podEndpoints(pods, "web"))
	require.Equal(t, []aws.CNIEndpoint{
		{IP: "192.0.2.1"}, {IP: "192.0.2.2"}, {IP: "192.0.2.3"}, {IP: "192.0.2.4"},
	}, podEndpoints(pods, ""))
}

// The fake client fails under race tests https://github.com/kubernetes/kubernetes/issues/95372
func TestAdapter_PodInformer(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := fake.NewClientset()
	pods := client.CoreV1().Pods("routing")
	a := (&Adapter{clientset: client}).WithTargetCNIPodSelector("routing", "app=router").WithTargetCNIPortName("web")
	updates := make(chan []aws.CNIEndpoint, 10)
	finished := make(chan error, 1)
	go func() { finished <- a.PodInformer(ctx, updates) }()

	expect := func(want ...aws.CNIEndpoint) {
		t.Helper()
		if want == nil {
			want = []aws.CNIEndpoint{}
		}
		select {
		case got := <-updates:
			require.Equal(t, want, got)
		case err := <-finished:
			t.Fatalf("informer exited before publishing %v: %v", want, err)
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %v", want)
		}
	}

	expect() // No Pods at startup is a real, empty snapshot.
	pod, err := pods.Create(ctx, runningPod("router", "192.0.2.1", 8080), metav1.CreateOptions{})
	require.NoError(t, err)
	expect(aws.CNIEndpoint{IP: "192.0.2.1", Port: 8080})

	pod.Spec.Containers[1].Ports[0].ContainerPort = 8081
	pod, err = pods.Update(ctx, pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	expect(aws.CNIEndpoint{IP: "192.0.2.1", Port: 8081})

	pod.Status.PodIP = "192.0.2.2"
	pod, err = pods.UpdateStatus(ctx, pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	expect(aws.CNIEndpoint{IP: "192.0.2.2", Port: 8081})

	pod.Spec.Containers[1].Ports = nil
	_, err = pods.Update(ctx, pod, metav1.UpdateOptions{})
	require.NoError(t, err)
	expect(aws.CNIEndpoint{IP: "192.0.2.2"})

	require.NoError(t, pods.Delete(ctx, pod.Name, metav1.DeleteOptions{}))
	expect()

	cancel()
	select {
	case err := <-finished:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("informer did not stop after cancellation")
	}
}
