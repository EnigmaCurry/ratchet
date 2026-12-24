package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/EnigmaCurry/ratchet/internal/model"
)

// setIfGiven sets *dst to *value, unless value is nil.
func setIfGiven[T any](dst, value *T) {
	if value != nil {
		*dst = *value
	}
}

// sameJSON reports whether a and b are the same in JSON.
func sameJSON(a, b any) bool {
	x, errX := json.Marshal(a)
	y, errY := json.Marshal(b)
	return errX == nil && errY == nil && bytes.Equal(x, y)
}

// changePod stores change, and nothing else of the Pod.
func (s *Server) changePod(ctx context.Context, podID string, change model.PodChange) (model.Pod, error) {
	_, after, err := s.deps.Store.EditPod(ctx, podID, func(model.Pod) (model.PodChange, error) { return change, nil })
	return after, err
}

// namesSealed reports whether the request has a setting that it can only change while the
// Pod is unlocked.
func (b *podMutationRequest) namesSealed() bool {
	return b.EnvPtr != nil || b.ExtraPackagesPtr != nil || b.EgressPolicy != nil || b.BashApprovalPolicy != nil
}

// podChange returns what body changes of the Pod, which is as the request found it. A setting
// that body does not have is not changed. Nor is one that is as stored: a page sends such
// ones along, and by the time that this is saved someone else can have stored another value.
// An error is the answer to the request, with status or, if that is 0, by writeStoreError.
func (s *Server) podChange(u model.User, pod model.Pod, body podMutationRequest) (c model.PodChange, status int, err error) {
	if err := podPrivilegeChange(&c, u, pod, body); err != nil {
		return c, http.StatusForbidden, err
	}
	if body.namesSealed() && s.isPodLocked(pod) {
		return c, 0, model.ErrPodLocked
	}
	if p := body.ExtraPackagesPtr; p != nil {
		clean, err := model.ValidateAptPackages(*p)
		if err != nil {
			return c, http.StatusBadRequest, err
		}
		if !slices.Equal(clean, pod.ExtraPackages) {
			c.ExtraPackages = &clean
		}
	}
	if body.EgressPolicy != nil {
		clean, err := model.NormalizeAndValidateEgressPolicy(body.EgressPolicy)
		if err != nil {
			return c, http.StatusBadRequest, err
		}
		if next := &clean; !sameJSON(next, pod.EgressPolicy) {
			c.EgressPolicy = &next
		}
	}
	if body.BashApprovalPolicy != nil {
		clean, err := model.NormalizeAndValidateBashApprovalPolicy(body.BashApprovalPolicy)
		if err != nil {
			return c, http.StatusBadRequest, err
		}
		if next := &clean; !sameJSON(next, pod.BashApprovalPolicy) {
			c.BashApprovalPolicy = &next
		}
	}
	limits := pod
	setIfGiven(&limits.CPULimit, body.CPULimitPtr)
	setIfGiven(&limits.MemoryLimitMB, body.MemoryLimitMBPtr)
	if err := s.validatePodLimits(limits.CPULimit, limits.MemoryLimitMB); err != nil {
		return c, http.StatusBadRequest, err
	}
	if limits.CPULimit != pod.CPULimit {
		c.CPULimit = &limits.CPULimit
	}
	if limits.MemoryLimitMB != pod.MemoryLimitMB {
		c.MemoryLimitMB = &limits.MemoryLimitMB
	}
	image, setBy, status, msg := s.resolveSandboxImageRequest(u, body.Pod.SandboxImage, pod.SandboxImage, pod.SandboxImageSetBy)
	if status != 0 {
		return c, status, errors.New(msg)
	}
	if image != strings.TrimSpace(pod.SandboxImage) {
		c.SandboxImage, c.SandboxImageSetBy = &image, &setBy
	}
	if body.EnvPtr != nil {
		if err := model.ValidatePodEnv(*body.EnvPtr); err != nil {
			return c, http.StatusBadRequest, err
		}
		if len(*body.EnvPtr)+len(pod.Env) > 0 && !sameJSON(*body.EnvPtr, pod.Env) {
			c.Env = body.EnvPtr
		}
	}

	if p := body.DisplayNamePtr; p != nil {
		name := *p
		if strings.TrimSpace(name) == "" {
			name = pod.Slug
		}
		if name != pod.DisplayName {
			c.DisplayName = &name
		}
	}
	if p := body.DisabledSkillsPtr; p != nil && !slices.Equal(*p, pod.DisabledSkills) {
		c.DisabledSkills = p
	}
	if p := body.SSHEnabledPtr; p != nil && *p != pod.SSHEnabled {
		c.SSHEnabled = p
	}
	if p := body.SpeechEnabledPtr; p != nil && *p != pod.SpeechEnabled {
		c.SpeechEnabled = p
	}
	// 0 is no value that these can have, and changes nothing.
	if n := body.Pod.IdleReapSeconds; n > 0 && n != pod.IdleReapSeconds {
		c.IdleReapSeconds = &n
	}
	if n := body.Pod.SortOrder; n != 0 && n != pod.SortOrder {
		c.SortOrder = &n
	}
	if pod.Encrypted {
		n := body.Pod.AutoLockSeconds
		switch {
		case n > 0:
			n = max(n, 60)
		case pod.AutoLockSeconds <= 0:
			n = model.DefaultAutoLockSeconds
		default:
			n = pod.AutoLockSeconds
		}
		if n != pod.AutoLockSeconds {
			c.AutoLockSeconds = &n
		}
	}
	return c, 0, nil
}

// podPrivilegeChange adds to c what body changes of the settings that let bots reach other
// Pods. Only an admin may, in either direction.
func podPrivilegeChange(c *model.PodChange, u model.User, pod model.Pod, body podMutationRequest) error {
	if p := body.PrivilegedPtr; p != nil && *p != pod.Privileged {
		if *p && !u.IsAdmin() {
			return errors.New("only admins may enable privileged Pods")
		}
		c.Privileged = p
	}
	if p := body.AllowPrivilegedMessagesPtr; p != nil && *p != pod.AllowPrivilegedMessages {
		c.AllowPrivilegedMessages = p
	}
	if p := body.AllowedPrivilegedPodsPtr; p != nil && !slices.Equal(*p, pod.AllowedPrivilegedPods) {
		c.AllowedPrivilegedPods = p
	}
	if (c.Privileged != nil || c.AllowPrivilegedMessages != nil || c.AllowedPrivilegedPods != nil) && !u.IsAdmin() {
		return errors.New("only admins may change whether a Pod is privileged, and which privileged Pods may message it")
	}
	return nil
}
