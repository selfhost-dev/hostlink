package diskunlock

import "fmt"

type LockSystem interface {
	Mounted(mountPoint string) (bool, error)
	MapperOpen(name string) bool
	Unmount(mountPoint string) error
	CloseLUKS(name string) error
	DetachLoop(file string) error
}

func Lock(system LockSystem, cfg Config) error {
	mounted, err := system.Mounted(cfg.MountPoint)
	if err != nil {
		return fmt.Errorf("checking %s: %w", cfg.MountPoint, err)
	}
	if mounted {
		if err := system.Unmount(cfg.MountPoint); err != nil {
			return fmt.Errorf("unmounting %s: %w", cfg.MountPoint, err)
		}
	}
	if system.MapperOpen(cfg.MapperName) {
		if err := system.CloseLUKS(cfg.MapperName); err != nil {
			return fmt.Errorf("closing %s: %w", cfg.MapperName, err)
		}
	}
	if err := system.DetachLoop(cfg.ContainerFile); err != nil {
		return fmt.Errorf("detaching %s: %w", cfg.ContainerFile, err)
	}
	return nil
}
