package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Cd1s/EngineX-OS/internal/installer/proto"
	"github.com/Cd1s/EngineX-OS/internal/installer/proto/azupdate"
	"github.com/Cd1s/EngineX-OS/internal/installer/proto/fastboot"
	"github.com/Cd1s/EngineX-OS/internal/installer/usb"
)

var (
	azFlashAttempts = 3
	azRetrySettle   = 4500 * time.Millisecond
	azReconnectWait = 15 * time.Second
)

type usbCandidate struct {
	info usb.DeviceInfo
	it   usb.Interface
	az   bool
	rock bool
	eps  proto.Endpoints
}

type updateSession struct {
	device   usb.Device
	fb       *fastboot.Client
	azTarget *usbCandidate
	board    string
}

func (o *options) enumerateUSB(ctx context.Context) ([]usb.DeviceInfo, error) {
	if o.USB == nil {
		var err error
		o.USB, err = usb.NewBackend()
		if err != nil {
			return nil, err
		}
	}
	return o.USB.Enumerate(ctx)
}

func usbLine(info usb.DeviceInfo) string {
	return fmt.Sprintf("%04x:%04x %s", info.VID, info.PID, info.Product)
}

func extractEndpoints(interfaces []usb.Interface, target usb.Interface, az bool) (proto.Endpoints, error) {
	var eps proto.Endpoints
	for _, it := range interfaces {
		if it.Number != target.Number || it.Alternate != target.Alternate || !updateInterface(it, az) {
			continue
		}
		for _, ep := range it.Endpoints {
			if ep.Attributes&3 != 2 {
				continue
			}
			if ep.Address&0x80 != 0 {
				if eps.In != 0 {
					return proto.Endpoints{}, errors.New("ambiguous update bulk IN endpoint")
				}
				eps.In = ep.Address
			} else {
				if eps.Out != 0 {
					return proto.Endpoints{}, errors.New("ambiguous update bulk OUT endpoint")
				}
				eps.Out, eps.MaxPacketSize = ep.Address, ep.MaxPacketSize
			}
		}
	}
	return eps, nil
}

func openUSB(ctx context.Context, o *options, c usbCandidate) (usb.Device, error) {
	dev, err := o.USB.Open(ctx, c.info.ID, c.it.Number, c.it.Alternate)
	if err != nil {
		var detail *usb.Error
		if errors.As(err, &detail) && detail.Kind == usb.Permission && goos == "linux" && geteuid() != 0 {
			o.hint("permission", "没有 USB 访问权限，请用 sudo 运行本工具。", "USB access denied; run this tool with sudo.")
		}
		return nil, err
	}
	return dev, nil
}

// tryUSB claims only a single supported update interface. RockUSB remains diagnostic.
func tryUSB(ctx context.Context, o *options, board string) (found bool, err error) {
	devices, err := o.enumerateUSB(ctx)
	if err != nil {
		return false, err
	}
	var candidates []usbCandidate
	for _, info := range devices {
		id := fmt.Sprintf("%04x:%04x", info.VID, info.PID)
		az := id == azID || id == azPrime4G2ID
		rock := goos == "windows" && (id == "2207:320a" || id == "2207:350b")
		if !az && !rock && gen1USB[id] == "" && gen2USB[id] == "" && id != "18d1:4ee0" && !(goos == "windows" && id == "2207:0006") {
			continue
		}
		interfaces := info.Interfaces
		if len(interfaces) == 0 {
			if !strings.EqualFold(info.Driver, "WinUSB") {
				continue
			}
			// WinUSB reports descriptors on Open; verify interface 0 there.
			interfaces = []usb.Interface{{}}
		}
		for _, it := range interfaces {
			if len(info.Interfaces) != 0 && !(rock && it.Class == 0xff) && !updateInterface(it, az) {
				continue
			}
			candidates = append(candidates, usbCandidate{info: info, it: it, az: az, rock: rock})
		}
	}
	if len(candidates) == 0 {
		return false, nil
	}
	if len(candidates) != 1 {
		return true, errors.New("multiple deck update interfaces found; connect only the deck to install")
	}
	c := candidates[0]
	if c.az {
		if o.RestoreStock {
			return true, errors.New("2nd-gen stock restore uses LAN/SSH --uninstall; nothing flashed")
		}
		if len(c.info.Interfaces) != 0 {
			// On Darwin, Enumerate() populates Interfaces with empty Endpoints until Open().
			// Validate descriptors eagerly only when enumeration already provided them (Linux),
			// and always defer Open() past the confirmation prompts.
			if len(c.it.Endpoints) != 0 {
				eps, epErr := extractEndpoints(c.info.Interfaces, c.it, true)
				if epErr != nil {
					return false, epErr
				}
				if vErr := eps.Validate(); vErr != nil {
					return false, vErr
				}
				c.eps = eps
			}
			s := &updateSession{azTarget: &c}
			return true, modeAZ(ctx, o, s, board, usbLine(c.info))
		}
	}
	dev, err := openUSB(ctx, o, c)
	if err != nil {
		return false, err
	}
	s := &updateSession{device: dev}
	defer func() {
		if s.device != nil {
			err = errors.Join(err, s.device.Close())
			s.device = nil
		}
	}()
	if c.rock {
		return true, errors.New("Rockchip 恢复模式的写入仍禁用，请使用 Firmware Update Mode；没有刷写任何东西 / Rockchip loader writes remain disabled; use Firmware Update Mode; nothing flashed")
	}
	eps, err := extractEndpoints(dev.Info().Interfaces, c.it, c.az)
	if err != nil {
		return false, err
	}
	if c.az {
		c.info, c.eps = dev.Info(), eps
		s.azTarget = &c
		return true, modeAZ(ctx, o, s, board, usbLine(c.info))
	}
	s.fb, err = fastboot.New(dev, eps, fastboot.WithOnInfo(func(info string) { fmt.Fprintln(o.Out, info) }))
	if err != nil {
		return false, err
	}
	product, err := s.fb.GetVar(ctx, "product")
	if err != nil {
		fallback, ok := proto.Gen1BoardByUSBID(c.info.VID, c.info.PID)
		if !errors.Is(err, fastboot.ErrUnsupportedVar) || !ok {
			return true, fmt.Errorf("cannot read the fastboot product: %w", err)
		}
		product = fallback.Code
	}
	s.board = boardCode(product)
	if _, _, known := lookupBoard(board); known && boardCode(board) != s.board {
		return true, errors.New("LAN board and selected USB deck disagree; nothing flashed")
	}
	return true, modeB(ctx, o, s)
}

func updateInterface(it usb.Interface, az bool) bool {
	if az {
		return it.Class == 0xff && it.Subclass == 0x61 && it.Protocol == 0x7a
	}
	return it.Class == 0xff && it.Subclass == 0x42 && it.Protocol == 3
}

func transferProgress(o *options) proto.ProgressFunc {
	lastPhase, lastPercent := "", -1
	return func(p proto.Progress) {
		percent := int(p.Sent * 100 / p.Total)
		if p.Phase != lastPhase || percent != lastPercent {
			fmt.Fprintf(o.Out, "%s: %d/%d bytes (%d%%)\n", p.Phase, p.Sent, p.Total, percent)
			lastPhase, lastPercent = p.Phase, percent
		}
	}
}

func flashFile(ctx context.Context, o *options, s *updateSession, partition, path string, maxDown int64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	info := s.device.Info()
	fallback, _ := proto.Gen1BoardByUSBID(info.VID, info.PID)
	return s.fb.Flash(ctx, partition, proto.Image{Data: f, Size: st.Size()}, fastboot.FlashOptions{
		ExpectedBoard: s.board, AllowMissingProductBoard: fallback.Code,
		MaxDownloadSize: maxDown, AllowSparse: true, SparseBlockSize: 512,
	}, transferProgress(o))
}

func usbMayHaveWritten(err error) bool {
	pending := []error{err}
	for len(pending) > 0 {
		cur := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if cur == nil {
			continue
		}
		if detail, ok := cur.(*usb.Error); ok && detail.MayHaveWritten {
			return true
		}
		switch wrapped := cur.(type) {
		case interface{ Unwrap() []error }:
			pending = append(pending, wrapped.Unwrap()...)
		case interface{ Unwrap() error }:
			pending = append(pending, wrapped.Unwrap())
		}
	}
	return false
}

func isHardAZAbort(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return true
	}
	var refused *azupdate.RefusedError
	if errors.As(err, &refused) {
		return true
	}
	var detail *usb.Error
	if errors.As(err, &detail) && (detail.Kind == usb.Permission || detail.Kind == usb.Unsupported) {
		return true
	}
	return false
}

// canRetryAZAttempt enforces usb.go's MayHaveWritten rule and azupdate.go's
// OutcomeUnknown invariant: only pre-send open errors and explicit StatusNoEntry
// rejections on all candidate partitions (ErrNoPartition) can safely retry.
func canRetryAZAttempt(ctx context.Context, sentPacket bool, err error) bool {
	if isHardAZAbort(ctx, err) || proto.IsOutcomeUnknown(err) || usbMayHaveWritten(err) {
		return false
	}
	var detail *usb.Error
	if errors.As(err, &detail) && (detail.Kind == usb.Timeout || detail.Kind == usb.Cancelled || detail.Kind == usb.Protocol) {
		return false
	}
	if !sentPacket {
		return true
	}
	return errors.Is(err, azupdate.ErrNoPartition)
}

func reconnectAZTarget(ctx context.Context, o *options, target *usbCandidate) error {
	step := 250 * time.Millisecond
	if azReconnectWait < step {
		step = azReconnectWait / 4
		if step < time.Millisecond {
			step = time.Millisecond
		}
	}
	deadline := time.Now().Add(azReconnectWait)
	for {
		devices, err := o.enumerateUSB(ctx)
		if err == nil {
			var matches []usbCandidate
			for _, info := range devices {
				if info.VID != target.info.VID || info.PID != target.info.PID {
					continue
				}
				interfaces := info.Interfaces
				if len(interfaces) == 0 {
					if !strings.EqualFold(info.Driver, "WinUSB") {
						continue
					}
					interfaces = []usb.Interface{{}}
				}
				for _, it := range interfaces {
					if len(info.Interfaces) != 0 && !updateInterface(it, true) {
						continue
					}
					matches = append(matches, usbCandidate{info: info, it: it, az: true})
				}
			}
			if len(matches) == 1 {
				next := matches[0]
				if len(next.info.Interfaces) != 0 && len(next.it.Endpoints) != 0 {
					eps, epErr := extractEndpoints(next.info.Interfaces, next.it, true)
					if epErr != nil {
						return epErr
					}
					if vErr := eps.Validate(); vErr != nil {
						return vErr
					}
					next.eps = eps
				}
				*target = next
				return nil
			}
			if len(matches) > 1 {
				return errors.New("multiple deck update interfaces found; connect only the deck to install")
			}
		}
		if time.Now().After(deadline) {
			if err != nil {
				return err
			}
			return errors.New("timed out waiting for the deck's Firmware Update Mode USB interface to reconnect")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(step):
		}
	}
}

func flashAZAttempt(ctx context.Context, o *options, s *updateSession, img proto.Image, seq uint32) (bool, error) {
	if s.device == nil {
		dev, err := openUSB(ctx, o, *s.azTarget)
		if err != nil {
			return false, err
		}
		eps, epErr := extractEndpoints(dev.Info().Interfaces, s.azTarget.it, true)
		if epErr != nil {
			_ = dev.Close()
			return false, epErr
		}
		if vErr := eps.Validate(); vErr != nil {
			_ = dev.Close()
			return false, vErr
		}
		s.azTarget.info = dev.Info()
		s.azTarget.eps = eps
		s.device = dev
	}
	dev := s.device
	s.device = nil
	cl, err := azupdate.New(dev, s.azTarget.eps, azupdate.WithInitialSeq(seq))
	if err != nil {
		_ = dev.Close()
		return false, err
	}
	_, writeErr := cl.WriteData(ctx, img, transferProgress(o))
	closeErr := dev.Close()
	if writeErr != nil {
		return true, writeErr
	}
	return true, closeErr
}

func usbFlash(ctx context.Context, o *options, s *updateSession, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if s.azTarget == nil {
		return errors.New("azupdate: missing USB target")
	}
	attempts := azFlashAttempts
	if attempts < 1 {
		attempts = 1
	}
	img := proto.Image{Data: f, Size: st.Size()}
	nextSeq := uint32(1)
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		var sentPacket bool
		sentPacket, lastErr = flashAZAttempt(ctx, o, s, img, nextSeq)
		if lastErr == nil {
			return nil
		}
		if !canRetryAZAttempt(ctx, sentPacket, lastErr) {
			break
		}
		if errors.Is(lastErr, azupdate.ErrNoPartition) {
			nextSeq += 2
		}
		if attempt == attempts {
			break
		}
		o.say(
			fmt.Sprintf("未开始写入数据前 USB 握手未完成，正在等待碟机更新接口复位后重试（第 %d/%d 次）…", attempt+1, attempts),
			fmt.Sprintf("USB setup did not complete before any data write; waiting for the deck's update interface to settle before retrying (attempt %d/%d)...", attempt+1, attempts),
		)
		if azRetrySettle > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(azRetrySettle):
			}
		}
		if recErr := reconnectAZTarget(ctx, o, s.azTarget); recErr != nil {
			lastErr = errors.Join(lastErr, recErr)
			break
		}
	}
	if !isHardAZAbort(ctx, lastErr) {
		o.say(
			"USB 写入中断。为避免在半传输状态下重复写入，安装器不会自动重放此次传输：请换用短且支持数据传输的 USB 线直连电脑主板接口（不要经过扩展坞、Hub 或松动转接头），长按碟机电源键彻底关机后重新进入 Firmware Update Mode，再次从头运行本安装器。外接 U 盘 / SD 卡音乐不受影响，内置 data 分区会从头完整写入。",
			"USB write was interrupted. To avoid replaying into a half-received session, the installer stopped safely: plug the deck directly into the computer with a short, data-rated USB cable (no hubs, docks, or loose adapters), hold Power to turn the deck off and boot back into Firmware Update Mode, then run enginex-installer again from the start. External USB/SD drives were untouched.",
		)
		return fmt.Errorf("%w (use a short direct data-rated USB cable without hubs/adapters, power-cycle back into Firmware Update Mode, and run enginex-installer again from the start)", lastErr)
	}
	return lastErr
}
