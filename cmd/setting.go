package cmd

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/service"

	"github.com/shirou/gopsutil/v4/net"
)

func settingGuardFailed(err error) {
	fmt.Fprintln(os.Stderr, "setting:", err)
	os.Exit(1)
}

func resetSetting() {
	if err := runMaintenanceGuardedVoid(resetSettingLocked); err != nil {
		settingGuardFailed(err)
	}
}

func resetSettingLocked() {
	err := database.InitDB(config.GetDBPath())
	if err != nil {
		fmt.Println(err)
		return
	}

	settingService := service.SettingService{}
	err = settingService.ResetSettings()
	if err != nil {
		fmt.Println("reset setting failed:", err)
	} else {
		fmt.Println("reset setting success")
	}
}

func updateSetting(port int, path string, subPort int, subPath string) {
	if err := runMaintenanceGuardedVoid(func() { updateSettingLocked(port, path, subPort, subPath) }); err != nil {
		settingGuardFailed(err)
	}
}

func updateSettingLocked(port int, path string, subPort int, subPath string) {
	err := database.InitDB(config.GetDBPath())
	if err != nil {
		fmt.Println(err)
		return
	}

	settingService := service.SettingService{}

	if port > 0 {
		err := settingService.SetPort(port)
		if err != nil {
			fmt.Println("set port failed:", err)
		} else {
			fmt.Println("set port success")
		}
	}
	if path != "" {
		err := settingService.SetWebPath(path)
		if err != nil {
			fmt.Println("set path failed:", err)
		} else {
			fmt.Println("set path success")
		}
	}
	if subPort > 0 {
		err := settingService.SetSubPort(subPort)
		if err != nil {
			fmt.Println("set sub port failed:", err)
		} else {
			fmt.Println("set sub port success")
		}
	}
	if subPath != "" {
		err := settingService.SetSubPath(subPath)
		if err != nil {
			fmt.Println("set sub path failed:", err)
		} else {
			fmt.Println("set sub path success")
		}
	}
}

func updateAndShowSetting(port int, path string, subPort int, subPath string) {
	if err := runMaintenanceGuardedVoid(func() {
		updateSettingLocked(port, path, subPort, subPath)
		showSettingLocked()
	}); err != nil {
		settingGuardFailed(err)
	}
}

func showSetting() {
	if err := runMaintenanceGuardedVoid(showSettingLocked); err != nil {
		settingGuardFailed(err)
	}
}

func showSettingLocked() {
	err := database.InitDB(config.GetDBPath())
	if err != nil {
		fmt.Println(err)
		return
	}
	settingService := service.SettingService{}
	allSetting, err := settingService.GetAllSetting()
	if err != nil {
		fmt.Println("get current port failed,error info:", err)
	}
	fmt.Println("Current panel settings:")
	fmt.Println("\tPanel port:\t", (*allSetting)["webPort"])
	fmt.Println("\tPanel path:\t", (*allSetting)["webPath"])
	if (*allSetting)["webListen"] != "" {
		fmt.Println("\tPanel IP:\t", (*allSetting)["webListen"])
	}
	if (*allSetting)["webDomain"] != "" {
		fmt.Println("\tPanel Domain:\t", (*allSetting)["webDomain"])
	}
	if (*allSetting)["webURI"] != "" {
		fmt.Println("\tPanel URI:\t", (*allSetting)["webURI"])
	}
	fmt.Println()
	fmt.Println("Current subscription settings:")
	fmt.Println("\tSub port:\t", (*allSetting)["subPort"])
	fmt.Println("\tSub path:\t", (*allSetting)["subPath"])
	if (*allSetting)["subListen"] != "" {
		fmt.Println("\tSub IP:\t", (*allSetting)["subListen"])
	}
	if (*allSetting)["subDomain"] != "" {
		fmt.Println("\tSub Domain:\t", (*allSetting)["subDomain"])
	}
	if (*allSetting)["subURI"] != "" {
		fmt.Println("\tSub URI:\t", (*allSetting)["subURI"])
	}
}

func getPublicIP() string {
	apis := []string{
		"https://api64.ipify.org",
		"https://ip.sb",
		"https://icanhazip.com",
		"https://ipinfo.io/ip",
		"https://checkip.amazonaws.com",
	}
	type result struct {
		ip  string
		err error
	}
	ch := make(chan result, len(apis))
	var wg sync.WaitGroup
	client := &http.Client{Timeout: 3 * time.Second}

	for _, api := range apis {
		wg.Add(1)
		go func(url string) {
			defer wg.Done()
			resp, err := client.Get(url)
			if err != nil {
				ch <- result{"", err}
				return
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				ch <- result{"", err}
				return
			}
			ch <- result{string(body), nil}
		}(api)
	}

	go func() {
		wg.Wait()
		close(ch)
	}()

	for res := range ch {
		if res.err == nil && res.ip != "" {
			return strings.TrimSpace(res.ip)
		}
	}
	return ""
}

type panelURIConfig struct {
	port     int
	basePath string
	listen   string
	domain   string
	keyFile  string
	certFile string
}

func loadPanelURIConfigLocked() (panelURIConfig, bool) {
	if err := database.InitDB(config.GetDBPath()); err != nil {
		fmt.Println(err)
		return panelURIConfig{}, false
	}
	settingService := service.SettingService{}
	Port, _ := settingService.GetPort()
	BasePath, _ := settingService.GetWebPath()
	Listen, _ := settingService.GetListen()
	Domain, _ := settingService.GetWebDomain()
	KeyFile, _ := settingService.GetKeyFile()
	CertFile, _ := settingService.GetCertFile()
	return panelURIConfig{
		port:     Port,
		basePath: BasePath,
		listen:   Listen,
		domain:   Domain,
		keyFile:  KeyFile,
		certFile: CertFile,
	}, true
}

// getPanelPublicIP is the production public-IP lookup. Tests replace it only
// with a local deterministic stub; production never reads any environment or
// request switch.
var getPanelPublicIP = getPublicIP

func getPanelURI() {
	var cfg panelURIConfig
	var aborted bool
	err := runMaintenanceGuarded(func() error {
		var ok bool
		cfg, ok = loadPanelURIConfigLocked()
		if !ok {
			aborted = true
		}
		return nil
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "uri:", err)
		os.Exit(1)
	}
	if aborted {
		return
	}
	renderPanelURI(cfg)
}

func renderPanelURI(cfg panelURIConfig) {
	TLS := false
	if cfg.keyFile != "" && cfg.certFile != "" {
		TLS = true
	}
	Proto := ""
	if TLS {
		Proto = "https://"
	} else {
		Proto = "http://"
	}
	PortText := fmt.Sprintf(":%d", cfg.port)
	if (cfg.port == 443 && TLS) || (cfg.port == 80 && !TLS) {
		PortText = ""
	}
	if len(cfg.domain) > 0 {
		fmt.Println(Proto + cfg.domain + PortText + cfg.basePath)
		return
	}
	if len(cfg.listen) > 0 {
		fmt.Println(Proto + cfg.listen + PortText + cfg.basePath)
		return
	}
	fmt.Println("Local address:")
	netInterfaces, _ := net.Interfaces()
	for i := 0; i < len(netInterfaces); i++ {
		if len(netInterfaces[i].Flags) > 2 && netInterfaces[i].Flags[0] == "up" && netInterfaces[i].Flags[1] != "loopback" {
			addrs := netInterfaces[i].Addrs
			for _, address := range addrs {
				IP := strings.Split(address.Addr, "/")[0]
				if strings.Contains(address.Addr, ".") {
					fmt.Println(Proto + IP + PortText + cfg.basePath)
				} else if !strings.HasPrefix(address.Addr, "fe80::") {
					fmt.Println(Proto + "[" + IP + "]" + PortText + cfg.basePath)
				}
			}
		}
	}
	pubIP := getPanelPublicIP()
	if pubIP != "" {
		fmt.Printf("\nGlobal address:\n%s%s%s\n", Proto, pubIP, PortText+cfg.basePath)
	}
}
