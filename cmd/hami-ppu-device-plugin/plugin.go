package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"k8s.io/klog/v2"

	dpapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
)

// server 实现单个资源规格的 device plugin server。
// 每个资源名（如 alibabacloud.com/ppu-28u.4g48gb）对应一个独立 socket。
type server struct {
	dpapi.UnimplementedDevicePluginServer

	resourceName string
	socketPath   string
	devDirPath   string

	mu        sync.RWMutex
	instances []DeviceInstance
	updates   chan []*dpapi.Device
	// lwExit 在每次 ListAndWatch 退出时收到信号（容量 1，仅作事件触发）。
	lwExit chan struct{}

	listener net.Listener
	grpcSrv  *grpc.Server
	// stop 关闭后 server 退出。
	stop chan struct{}
	// done 在 server 完全退出后关闭。
	done chan struct{}
}

func newServer(resourceName, devDirPath string, instances []DeviceInstance) *server {
	socketName := strings.ReplaceAll(resourceName, "/", "-") + ".sock"
	return &server{
		resourceName: resourceName,
		socketPath:   filepath.Join(devDirPath, socketName),
		devDirPath:   devDirPath,
		instances:    instances,
		updates:      make(chan []*dpapi.Device, 4),
		lwExit:       make(chan struct{}, 1),
		stop:         make(chan struct{}),
		done:         make(chan struct{}),
	}
}

func (s *server) devicesLocked() []*dpapi.Device {
	devs := make([]*dpapi.Device, 0, len(s.instances))
	for i := range s.instances {
		devs = append(devs, &dpapi.Device{
			ID:     s.instances[i].DeviceID(),
			Health: dpapi.Healthy,
		})
	}
	return devs
}

// instanceCount 返回当前实例数。
func (s *server) instanceCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.instances)
}

// Update 刷新实例清单并推送给 ListAndWatch 订阅者。
// 清单未变化时跳过推送，避免无谓重发占满 channel。
func (s *server) Update(instances []DeviceInstance) {
	s.mu.Lock()
	if instancesEqual(s.instances, instances) {
		s.mu.Unlock()
		return
	}
	s.instances = instances
	devs := s.devicesLocked()
	s.mu.Unlock()
	select {
	case s.updates <- devs:
	default:
		klog.Errorf("update channel full for %s, dropping update (ListAndWatch dead? watchdog will re-register)", s.resourceName)
	}
}

func instancesEqual(a, b []DeviceInstance) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].DeviceID() != b[i].DeviceID() {
			return false
		}
	}
	return true
}

// Serve 启动 gRPC server 并注册到 kubelet。返回后 server 已在服务。
func (s *server) Serve(ctx context.Context) error {
	_ = os.Remove(s.socketPath)
	listener, err := net.Listen("unix", s.socketPath)
	if err != nil {
		return fmt.Errorf("listen %s: %w", s.socketPath, err)
	}
	s.listener = listener
	s.grpcSrv = grpc.NewServer()
	dpapi.RegisterDevicePluginServer(s.grpcSrv, s)

	go func() {
		defer close(s.done)
		<-s.stop
		s.grpcSrv.Stop()
	}()

	go func() {
		if err := s.grpcSrv.Serve(listener); err != nil {
			klog.Errorf("grpc serve %s: %v", s.resourceName, err)
		}
	}()

	if err := s.registerWithKubelet(ctx); err != nil {
		s.grpcSrv.Stop()
		return fmt.Errorf("register %s: %w", s.resourceName, err)
	}
	go s.watchListAndWatch(ctx)
	klog.Infof("serving %s on %s (%d devices)", s.resourceName, s.socketPath, s.instanceCount())
	return nil
}

// watchListAndWatch 在 ListAndWatch 退出后自动重新注册到 kubelet。
// kubelet 断开 ListAndWatch 后不会主动重连，必须由插件重新 Register
// 才能重建流；否则 channel 积压、资源状态僵死（v2 实测 13:05:47 断流
// 后 ppu 资源归零 40 分钟未自愈）。注册失败按指数退避重试。
func (s *server) watchListAndWatch(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.lwExit:
		}
		klog.Errorf("ListAndWatch for %s exited; re-registering with kubelet", s.resourceName)
		backoff := time.Second
		for {
			if ctx.Err() != nil {
				return
			}
			regCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := s.registerWithKubelet(regCtx)
			cancel()
			if err == nil {
				klog.Infof("re-registered %s with kubelet after ListAndWatch exit", s.resourceName)
				break
			}
			klog.Errorf("re-register %s: %v (retry in %s)", s.resourceName, err, backoff)
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return
			}
			if backoff < 30*time.Second {
				backoff *= 2
			}
		}
	}
}

func (s *server) registerWithKubelet(ctx context.Context) error {
	kubeletSocket := "unix://" + filepath.Join(s.devDirPath, "kubelet.sock")
	conn, err := grpc.NewClient(kubeletSocket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return fmt.Errorf("dial kubelet: %w", err)
	}
	defer conn.Close()
	client := dpapi.NewRegistrationClient(conn)
	req := &dpapi.RegisterRequest{
		Version:      dpapi.Version,
		Endpoint:     filepath.Base(s.socketPath),
		ResourceName: s.resourceName,
	}
	regCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := client.Register(regCtx, req); err != nil {
		return fmt.Errorf("kubelet register rpc: %w", err)
	}
	return nil
}

// Stop 关闭 server 并清理 socket 文件。
func (s *server) Stop() {
	select {
	case <-s.stop:
		return
	default:
		close(s.stop)
	}
	<-s.done
	_ = os.Remove(s.socketPath)
}

func (s *server) findInstance(id string) (DeviceInstance, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.instances {
		if s.instances[i].DeviceID() == id {
			return s.instances[i], true
		}
	}
	return DeviceInstance{}, false
}

// deviceMounts 返回实例的设备节点挂载（整卡节点 + 控制设备）。
func deviceMounts(inst DeviceInstance) []*dpapi.Mount {
	return []*dpapi.Mount{
		{
			HostPath:      inst.PPUDevicePath(),
			ContainerPath: inst.PPUDevicePath(),
		},
		{
			HostPath:      "/dev/alixpu",
			ContainerPath: "/dev/alixpu",
		},
		{
			HostPath:      "/dev/alixpu_ctl",
			ContainerPath: "/dev/alixpu_ctl",
		},
	}
}

// ListAndWatch 周期推送设备清单。
// 退出（kubelet 断流/stop）时发 lwExit 信号，由 watchdog 重新注册。
func (s *server) ListAndWatch(_ *dpapi.Empty, stream dpapi.DevicePlugin_ListAndWatchServer) error {
	defer func() {
		select {
		case s.lwExit <- struct{}{}:
		default:
		}
	}()
	s.mu.RLock()
	devs := s.devicesLocked()
	s.mu.RUnlock()
	if err := stream.Send(&dpapi.ListAndWatchResponse{Devices: devs}); err != nil {
		klog.Errorf("ListAndWatch %s: initial send: %v", s.resourceName, err)
		return err
	}
	for {
		select {
		case devs := <-s.updates:
			if err := stream.Send(&dpapi.ListAndWatchResponse{Devices: devs}); err != nil {
				klog.Errorf("ListAndWatch %s: send update: %v", s.resourceName, err)
				return err
			}
		case <-s.stop:
			return nil
		case <-stream.Context().Done():
			klog.Errorf("ListAndWatch %s: context done: %v", s.resourceName, stream.Context().Err())
			return nil
		}
	}
}

// Allocate 返回挂载与 env：
//   - 整卡实例：仅设备节点挂载；
//   - MIG 实例：挂载 + CUDA_VISIBLE_DEVICES=MIG-<uuid>[,...]（NVIDIA MIG
//     惯例，多实例逗号分隔，CUDA 兼容层若支持直接生效）+
//     PPU_MIG_VISIBLE_DEVICES=<ppu>:<gi>:<ci>[,...]（自研约定，GI/CI
//     经 lci 对齐缺失时省略）。
//
// 同容器多实例（多卡或多个同规格 MIG）时挂载按 (hostPath, containerPath)
// 去重——/dev/alixpu 与 /dev/alixpu_ctl 对全部实例相同，重复项会导致
// kubelet 生成冲突 volume。
func (s *server) Allocate(_ context.Context, req *dpapi.AllocateRequest) (*dpapi.AllocateResponse, error) {
	resp := &dpapi.AllocateResponse{}
	for _, cr := range req.ContainerRequests {
		car := &dpapi.ContainerAllocateResponse{
			Envs:   map[string]string{},
			Mounts: []*dpapi.Mount{},
		}
		var migUUIDs, migCoords []string
		seenMounts := map[string]bool{}
		for _, id := range cr.DevicesIds {
			inst, ok := s.findInstance(id)
			if !ok {
				return nil, fmt.Errorf("unknown device %q on %s", id, s.resourceName)
			}
			for _, m := range deviceMounts(inst) {
				key := m.HostPath + ":" + m.ContainerPath
				if !seenMounts[key] {
					seenMounts[key] = true
					car.Mounts = append(car.Mounts, m)
				}
			}
			if !inst.IsWhole() {
				migUUIDs = append(migUUIDs, inst.MIG.UUID)
				if inst.GIID >= 0 {
					migCoords = append(migCoords, fmt.Sprintf("%d:%d:%d", inst.Card.PPU, inst.GIID, inst.CIID))
				}
			}
		}
		if len(migUUIDs) > 0 {
			car.Envs["CUDA_VISIBLE_DEVICES"] = strings.Join(migUUIDs, ",")
			if len(migCoords) > 0 {
				car.Envs["PPU_MIG_VISIBLE_DEVICES"] = strings.Join(migCoords, ",")
			}
		}
		resp.ContainerResponses = append(resp.ContainerResponses, car)
	}
	return resp, nil
}

// GetPreferredAllocation 全选请求的设备 ID（无拓扑偏好）。
func (s *server) GetPreferredAllocation(_ context.Context, req *dpapi.PreferredAllocationRequest) (*dpapi.PreferredAllocationResponse, error) {
	resp := &dpapi.PreferredAllocationResponse{}
	for _, cr := range req.ContainerRequests {
		resp.ContainerResponses = append(resp.ContainerResponses, &dpapi.ContainerPreferredAllocationResponse{
			DeviceIDs: cr.MustIncludeDeviceIDs,
		})
	}
	return resp, nil
}

// GetDevicePluginOptions 声明无需 PreStartContainer。
func (s *server) GetDevicePluginOptions(_ context.Context, _ *dpapi.Empty) (*dpapi.DevicePluginOptions, error) {
	return &dpapi.DevicePluginOptions{}, nil
}

// PreStartContainer 无操作。
func (s *server) PreStartContainer(_ context.Context, _ *dpapi.PreStartContainerRequest) (*dpapi.PreStartContainerResponse, error) {
	return &dpapi.PreStartContainerResponse{}, nil
}

// parseDeviceIDPPU 从设备 ID 提取卡号（"ppu15..." → 15），供运维排障。
func parseDeviceIDPPU(id string) (int, error) {
	if !strings.HasPrefix(id, "ppu") {
		return -1, fmt.Errorf("bad device id %q", id)
	}
	rest := strings.TrimPrefix(id, "ppu")
	num := rest
	for i, r := range rest {
		if r < '0' || r > '9' {
			num = rest[:i]
			break
		}
	}
	return strconv.Atoi(num)
}
