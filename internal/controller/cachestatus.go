package controller

import (
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// cacheHealth is the state of the model cache, as the ModelCacheReady condition.
type cacheHealth struct {
	status  metav1.ConditionStatus
	reason  string
	message string
}

// evaluateCache derives the cache state from the volume and from the newest pod's
// preloader init container. It is a pure function.
//
//	Empty        nothing has populated the cache yet
//	Populating   a preloader is running (downloading, verifying, or waiting its turn)
//	Ready        the newest preloader finished successfully
//	Failed       the newest preloader failed
//	Provisioned  the volume is usable; nothing preloads it (preload is off)
func evaluateCache(pvc *corev1.PersistentVolumeClaim, pods []corev1.Pod, persistent, preload bool) cacheHealth {
	if persistent {
		switch {
		case pvc == nil:
			return cacheHealth{metav1.ConditionFalse, "Empty", "the cache volume has not been created yet"}
		case pvc.Status.Phase == corev1.ClaimLost:
			return cacheHealth{metav1.ConditionFalse, "Failed", "the cache volume claim is lost"}
		case pvc.Status.Phase != corev1.ClaimBound:
			return cacheHealth{metav1.ConditionFalse, "Empty", "waiting for the cache volume to bind (a WaitForFirstConsumer storage class binds it when the first pod is scheduled)"}
		}
	}
	if !preload {
		return cacheHealth{metav1.ConditionTrue, "Provisioned", "the cache volume is mounted; the model server fills it at runtime"}
	}

	pod, cs := newestPreloader(pods)
	if pod == nil {
		return cacheHealth{metav1.ConditionFalse, "Empty", "waiting for the first preloader to start"}
	}
	st := cs.State
	switch {
	case st.Terminated != nil && st.Terminated.ExitCode == 0:
		return cacheHealth{metav1.ConditionTrue, "Ready", fmt.Sprintf("cache verified by pod %s", pod.Name)}
	case st.Running != nil:
		return cacheHealth{metav1.ConditionFalse, "Populating", fmt.Sprintf("pod %s is populating or verifying the cache", pod.Name)}
	case st.Terminated != nil:
		return cacheHealth{metav1.ConditionFalse, "Failed", failureText(pod.Name, st.Terminated)}
	case st.Waiting != nil && cs.LastTerminationState.Terminated != nil && cs.LastTerminationState.Terminated.ExitCode != 0:
		return cacheHealth{metav1.ConditionFalse, "Failed", failureText(pod.Name, cs.LastTerminationState.Terminated)}
	}
	return cacheHealth{metav1.ConditionFalse, "Empty", fmt.Sprintf("waiting for pod %s to start the preloader", pod.Name)}
}

func failureText(pod string, t *corev1.ContainerStateTerminated) string {
	msg := t.Message
	if msg == "" {
		msg = t.Reason
	}
	return fmt.Sprintf("pod %s: the preloader exited with code %d: %s", pod, t.ExitCode, msg)
}

// newestPreloader finds the most recently created live pod that reports a status
// for the preloader init container.
func newestPreloader(pods []corev1.Pod) (*corev1.Pod, *corev1.ContainerStatus) {
	var best *corev1.Pod
	var bestStatus *corev1.ContainerStatus
	for i := range pods {
		p := &pods[i]
		if p.DeletionTimestamp != nil {
			continue
		}
		var cs *corev1.ContainerStatus
		for j := range p.Status.InitContainerStatuses {
			if p.Status.InitContainerStatuses[j].Name == preloaderContainerName {
				cs = &p.Status.InitContainerStatuses[j]
				break
			}
		}
		if cs == nil {
			continue
		}
		newer := best == nil ||
			p.CreationTimestamp.After(best.CreationTimestamp.Time) ||
			(p.CreationTimestamp.Equal(&best.CreationTimestamp) && p.Name > best.Name)
		if newer {
			best, bestStatus = p, cs
		}
	}
	return best, bestStatus
}
