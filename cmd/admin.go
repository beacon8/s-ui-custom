package cmd

import (
	"bufio"
	"fmt"
	"os"
	"strings"

	"github.com/alireza0/s-ui/config"
	"github.com/alireza0/s-ui/database"
	"github.com/alireza0/s-ui/service"
)

// confirm asks before an irreversible change. It returns false when there is no
// terminal to ask on, so a script that reaches this by accident stops rather
// than proceeding unattended.
func confirm(prompt string) bool {
	fmt.Print(prompt)
	answer, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		fmt.Println()
		return false
	}
	answer = strings.ToLower(strings.TrimSpace(answer))
	return answer == "y" || answer == "yes"
}

// resetAdmin puts the credentials back to admin/admin.
//
// assumeYes comes from -yes. Without a prompt, a mistyped command turned a
// live panel into one with the best-known default credentials in the world,
// reachable from the internet, with nothing printed that looked like a
// warning.
func freshStatus() (int, error) {
	code := 1
	err := runMaintenanceGuarded(func() error {
		fresh, freshErr := database.IsFresh()
		if freshErr != nil {
			return freshErr
		}
		if fresh {
			code = 0
		} else {
			code = 1
		}
		return nil
	})
	if err != nil {
		return 2, err
	}
	return code, nil
}

func adminGuardFailed(err error) {
	fmt.Fprintln(os.Stderr, "admin:", err)
	os.Exit(1)
}

// checkFresh answers whether the configured database still has no admin user:
// exit 0 fresh, exit 1 already initialised, exit 2 connection or configuration
// error. The installer must tell "already installed" apart from "cannot tell",
// because treating an unreachable PostgreSQL as non-fresh would skip the
// credential setup and start against the wrong assumption.
func checkFresh() {
	code, err := freshStatus()
	if err != nil {
		fmt.Fprintln(os.Stderr, "admin -fresh:", err)
	}
	if code != 0 {
		os.Exit(code)
	}
}

func resetAdmin(assumeYes bool) {
	if !assumeYes {
		fmt.Println("This resets the first admin account to the username \"admin\" and the password \"admin\".")
		fmt.Println("Anyone who can reach the panel will be able to log in until you change it.")
		if !confirm("Type y to continue: ") {
			fmt.Println("cancelled")
			return
		}
	}
	if err := runMaintenanceGuardedVoid(resetAdminLocked); err != nil {
		adminGuardFailed(err)
	}
}

func resetAdminLocked() {
	err := database.InitDB(config.GetDBPath())
	if err != nil {
		fmt.Println(err)
		return
	}

	userService := service.UserService{}
	err = userService.UpdateFirstUser("admin", "admin")
	if err != nil {
		fmt.Println("reset admin credentials failed:", err)
		return
	}
	fmt.Println("reset admin credentials success")
	fmt.Println("Change them now: s-ui admin -username <user> -password <pass>")
}

func updateAdmin(username string, password string) {
	if err := runMaintenanceGuardedVoid(func() { updateAdminLocked(username, password) }); err != nil {
		adminGuardFailed(err)
	}
}

func updateAdminLocked(username string, password string) {
	err := database.InitDB(config.GetDBPath())
	if err != nil {
		fmt.Println(err)
		return
	}

	if username != "" || password != "" {
		userService := service.UserService{}
		err := userService.UpdateFirstUser(username, password)
		if err != nil {
			fmt.Println("reset admin credentials failed:", err)
		} else {
			fmt.Println("reset admin credentials success")
		}
	}
}

func updateAndShowAdmin(username string, password string) {
	if err := runMaintenanceGuardedVoid(func() {
		updateAdminLocked(username, password)
		showAdminLocked()
	}); err != nil {
		adminGuardFailed(err)
	}
}

func showAdmin() {
	if err := runMaintenanceGuardedVoid(showAdminLocked); err != nil {
		adminGuardFailed(err)
	}
}

func showAdminLocked() {
	err := database.InitDB(config.GetDBPath())
	if err != nil {
		fmt.Println(err)
		return
	}
	userService := service.UserService{}
	userModel, err := userService.GetFirstUser()
	if err != nil {
		fmt.Println("get current user info failed,error info:", err)
	}
	username := userModel.Username
	userpasswd := userModel.Password
	if (username == "") || (userpasswd == "") {
		fmt.Println("current username or password is empty")
	}
	fmt.Println("First admin credentials:")
	fmt.Println("\tUsername:\t", username)
	fmt.Println("\tPassword:\t <hashed, not recoverable>")
	fmt.Println("To set a new password, run: s-ui admin -username <user> -password <pass>")
}
