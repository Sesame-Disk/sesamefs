//go:build integration

package integration

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func importGroupMembers(t *testing.T, c *testClient, group, emails string) *http.Response {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("file", "members.csv")
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	fmt.Fprint(part, emails)
	form.Close()
	req, err := http.NewRequest(http.MethodPost, c.baseURL+group+"members/import/", &body)
	if err != nil {
		t.Fatalf("create import request: %v", err)
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("Authorization", "Token "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatalf("import members: %v", err)
	}
	return resp
}

func assertFailedMember(t *testing.T, label string, resp *http.Response, wantFailed, wantReason, wantAdded string) {
	t.Helper()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("%s: status=%d body=%s", label, resp.StatusCode, responseBody(t, resp))
		return
	}
	got := responseJSON(t, resp)
	failed, _ := got["failed"].([]interface{})
	added, _ := got["success"].([]interface{})
	if len(failed) != 1 || len(added) != 1 {
		t.Errorf("%s: failed=%v success=%v, want one of each", label, failed, added)
		return
	}
	item, _ := failed[0].(map[string]interface{})
	if item["email"] != wantFailed || item["error_msg"] != wantReason {
		t.Errorf("%s: failed=%v, want %s: %s", label, item, wantFailed, wantReason)
	}
	addedEmail := added[0]
	if member, ok := addedEmail.(map[string]interface{}); ok {
		addedEmail = member["email"]
	}
	if addedEmail != wantAdded {
		t.Errorf("%s: added %v, want %s", label, addedEmail, wantAdded)
	}
}

// Group membership and roles decide who reaches and manages a group's libraries.
func TestGroupMembershipAuthority(t *testing.T) {
	stamp := time.Now().UnixNano()
	tenant := provisionIsolatedTenant(t, "group-members")
	// The default plan has no groups.
	updateAdminOrganization(t, tenant.orgID, map[string]interface{}{"plan": "pro", "quota_policy": "soft"})
	adminEmail, groupAdmin := createMemberKeyClient(t, tenant, fmt.Sprintf("group-admin-%d", stamp))
	memberEmail, member := createMemberKeyClient(t, tenant, fmt.Sprintf("group-member-%d", stamp))
	outsiderEmail, outsider := createMemberKeyClient(t, tenant, fmt.Sprintf("group-outsider-%d", stamp))
	groupID := createGroupForRegressionTest(t, tenant.client, fmt.Sprintf("inttest-group-members-%d", stamp))
	group := "/api/v2.1/groups/" + groupID + "/"
	memberPath := func(email string) string { return "members/" + url.PathEscape(email) + "/" }
	add := func(c *testClient, email, role string) *http.Response {
		return c.PostJSON(t, group+"members/", map[string]string{"email": email, "role": role})
	}
	expectRole := func(label, email, want string) {
		t.Helper()
		if got := groupMemberRole(t, groupID, email); got != want {
			t.Errorf("%s: role of %s = %q, want %q", label, email, got, want)
		}
	}

	assertStatus(t, "owner adds an admin", add(tenant.client, adminEmail, "admin"), http.StatusOK)
	expectRole("owner adds an admin", adminEmail, "admin")
	assertStatus(t, "admin adds a member", add(groupAdmin, memberEmail, ""), http.StatusOK)
	expectRole("admin adds a member", memberEmail, "member")

	t.Run("added role", func(t *testing.T) {
		assertStatus(t, "admin adds an owner", add(groupAdmin, outsiderEmail, "owner"), http.StatusBadRequest)
		assertStatus(t, "owner adds an owner", add(tenant.client, outsiderEmail, "owner"), http.StatusBadRequest)
		assertStatus(t, "unknown role", add(tenant.client, outsiderEmail, "superuser"), http.StatusBadRequest)
		assertStatus(t, "admin adds an admin", add(groupAdmin, outsiderEmail, "admin"), http.StatusForbidden)
		assertStatus(t, "member adds a member", add(member, outsiderEmail, "member"), http.StatusForbidden)
		expectRole("refused additions", outsiderEmail, "")
	})

	t.Run("member list", func(t *testing.T) {
		for _, c := range []scopeTestCredential{{"owner", tenant.client}, {"admin", groupAdmin}, {"member", member}} {
			assertStatus(t, c.name+" lists members", c.client.Get(t, group+"members/"), http.StatusOK)
		}
		assertStatus(t, "same organization, not a member", outsider.Get(t, group+"members/"), http.StatusForbidden)
		assertStatus(t, "another organization", userClient.Get(t, group+"members/"), http.StatusNotFound)
	})

	t.Run("role change", func(t *testing.T) {
		ownerEmail := tenant.email
		orgMembers := "/api/v2.1/org/" + tenant.orgID + "/admin/groups/" + groupID + "/"
		sysMembers := "/api/v2.1/admin/groups/" + groupID + "/"
		for _, route := range []struct {
			name, base string
			client     *testClient
		}{
			{"group", group, tenant.client},
			{"organization admin", orgMembers, tenant.adminClient},
			{"system admin", sysMembers, superadminClient},
		} {
			set := func(email string, isAdmin interface{}) *http.Response {
				return route.client.PutJSON(t, route.base+memberPath(email), map[string]interface{}{"is_admin": isAdmin})
			}
			assertStatus(t, route.name+" route: non-member", set(outsiderEmail, true), http.StatusNotFound)
			expectRole(route.name+" route: non-member", outsiderEmail, "")
			assertStatus(t, route.name+" route: owner", set(ownerEmail, false), http.StatusForbidden)
			expectRole(route.name+" route: owner", ownerEmail, "owner")
			assertStatus(t, route.name+" route: promote", set(memberEmail, true), http.StatusOK)
			expectRole(route.name+" route: promote", memberEmail, "admin")
			assertStatus(t, route.name+" route: text instead of a boolean", set(memberEmail, "True"), http.StatusBadRequest)
			expectRole(route.name+" route: text instead of a boolean", memberEmail, "admin")
			assertStatus(t, route.name+" route: null", set(memberEmail, nil), http.StatusBadRequest)
			assertStatus(t, route.name+" route: empty body", route.client.PutJSON(t, route.base+memberPath(memberEmail), map[string]interface{}{}), http.StatusBadRequest)
			expectRole(route.name+" route: no value", memberEmail, "admin")
			assertStatus(t, route.name+" route: demote", set(memberEmail, false), http.StatusOK)
			expectRole(route.name+" route: demote", memberEmail, "member")
		}
		assertStatus(t, "admin changes a role", groupAdmin.PutJSON(t, group+memberPath(memberEmail), map[string]bool{"is_admin": true}), http.StatusForbidden)
	})

	t.Run("administration routes keep the owner", func(t *testing.T) {
		orgGroup := "/api/v2.1/org/" + tenant.orgID + "/admin/groups/" + groupID + "/"
		sysGroup := "/api/v2.1/admin/groups/" + groupID + "/"
		assertStatus(t, "organization admin adds the owner again", tenant.adminClient.PostJSON(t, orgGroup+"members/",
			map[string]string{"email": tenant.email}), http.StatusBadRequest)
		assertFailedMember(t, "system admin adds the owner again", superadminClient.PostJSON(t, sysGroup+"members/",
			map[string][]string{"emails": {tenant.email, outsiderEmail}}), tenant.email, "User is already a member of this group.", outsiderEmail)
		assertStatus(t, "organization admin removes the owner", tenant.adminClient.Delete(t, orgGroup+memberPath(tenant.email)), http.StatusForbidden)
		assertStatus(t, "system admin removes the owner", superadminClient.Delete(t, sysGroup+memberPath(tenant.email)), http.StatusForbidden)
		expectRole("administration routes", tenant.email, "owner")

		assertStatus(t, "system admin removes a member", superadminClient.Delete(t, sysGroup+memberPath(outsiderEmail)), http.StatusOK)
		assertStatus(t, "organization admin adds a member", tenant.adminClient.PostJSON(t, orgGroup+"members/",
			map[string]string{"email": outsiderEmail}), http.StatusOK)
		assertStatus(t, "organization admin removes a member", tenant.adminClient.Delete(t, orgGroup+memberPath(outsiderEmail)), http.StatusOK)
		expectRole("removed", outsiderEmail, "")
	})

	t.Run("another organization's user", func(t *testing.T) {
		assertStatus(t, "add", add(tenant.client, defaultUserEmail, ""), http.StatusNotFound)
		assertStatus(t, "transfer", tenant.client.PutJSON(t, group, map[string]string{"owner": defaultUserEmail}), http.StatusNotFound)
		assertFailedMember(t, "bulk add", groupAdmin.PostJSON(t, group+"members/bulk/", map[string][]string{
			"emails": {defaultUserEmail, outsiderEmail},
		}), defaultUserEmail, "user not found", outsiderEmail)
		assertStatus(t, "remove", groupAdmin.Delete(t, group+memberPath(outsiderEmail)), http.StatusOK)
		assertFailedMember(t, "import", importGroupMembers(t, groupAdmin, group, defaultUserEmail+"\n"+outsiderEmail+"\n"), defaultUserEmail, "user not found", outsiderEmail)
		expectRole("refused additions", defaultUserEmail, "")
		expectRole("refused transfer", tenant.email, "owner")
	})

	t.Run("removal does not reveal accounts", func(t *testing.T) {
		unknownEmail := fmt.Sprintf("group-unknown-%d@example.com", stamp)
		remove := func(c *testClient, email string) string {
			resp := c.Delete(t, group+memberPath(email))
			return fmt.Sprintf("%d %s", resp.StatusCode, responseBody(t, resp))
		}
		for _, c := range []struct {
			name   string
			client *testClient
			status string
		}{{"member", member, "403"}, {"admin", groupAdmin, "404"}, {"owner", tenant.client, "404"}} {
			unknown, foreign := remove(c.client, unknownEmail), remove(c.client, defaultUserEmail)
			if unknown != foreign || !strings.HasPrefix(foreign, c.status) {
				t.Errorf("%s: unknown account %q, another organization's account %q, want the same %s", c.name, unknown, foreign, c.status)
			}
		}
	})

	// Rows that the defect may have left behind must give no authority.
	t.Run("leftover member of another organization", func(t *testing.T) {
		userID, _ := lookupUserIDByEmail(t, defaultUserEmail)
		if err := shareProjectionDBForTest(t).Session().Query(
			`INSERT INTO group_members (group_id, user_id, role, added_at) VALUES (?, ?, 'admin', ?)`, groupID, userID, time.Now(),
		).Exec(); err != nil {
			t.Fatalf("insert leftover member: %v", err)
		}
		assertStatus(t, "list members", userClient.Get(t, group+"members/"), http.StatusNotFound)
		assertStatus(t, "rename", userClient.PutJSON(t, group, map[string]string{"name": "taken"}), http.StatusForbidden)
		assertStatus(t, "remove a member", userClient.Delete(t, group+memberPath(memberEmail)), http.StatusForbidden)
		assertStatus(t, "owner removes the leftover", tenant.client.Delete(t, group+memberPath(defaultUserEmail)), http.StatusOK)
		expectRole("owner removes the leftover", defaultUserEmail, "")
	})

	t.Run("transfer leaves one owner", func(t *testing.T) {
		userID, _ := lookupUserIDByEmail(t, memberEmail)
		outsiderID, _ := lookupUserIDByEmail(t, outsiderEmail)
		session := shareProjectionDBForTest(t).Session()
		exec := func(query string, args ...interface{}) {
			t.Helper()
			if err := session.Query(query, args...).Exec(); err != nil {
				t.Fatalf("prepare group: %v", err)
			}
		}
		if resp := tenant.client.Delete(t, group+memberPath(outsiderEmail)); resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
			t.Fatalf("remove outsider: status=%d", resp.StatusCode)
		}
		for _, route := range []struct {
			name, path, field string
			client            *testClient
		}{
			{"group", group, "owner", tenant.client},
			{"organization admin", "/api/v2.1/org/" + tenant.orgID + "/admin/groups/" + groupID + "/transfer/", "new_owner", tenant.adminClient},
			{"system admin", "/api/v2.1/admin/groups/" + groupID + "/", "new_owner", superadminClient},
		} {
			// The recorded creator has left, and a second owner remains: states
			// that OIDC group sync and older versions can leave.
			exec(`UPDATE groups SET creator_id = ? WHERE org_id = ? AND group_id = ?`, outsiderID, tenant.orgID, groupID)
			exec(`UPDATE group_members SET role = 'owner' WHERE group_id = ? AND user_id = ?`, groupID, userID)
			assertStatus(t, route.name+" route", route.client.PutJSON(t, route.path, map[string]string{route.field: adminEmail}), http.StatusOK)
			expectRole(route.name+" route: new owner", adminEmail, "owner")
			expectRole(route.name+" route: previous owner", tenant.email, "member")
			expectRole(route.name+" route: second owner", memberEmail, "member")
			expectRole(route.name+" route: creator who left", outsiderEmail, "")
			assertStatus(t, route.name+" route: libraries for the creator who left", outsider.Get(t, group+"libraries/"), http.StatusForbidden)
			assertStatus(t, route.name+" route: transfer back", groupAdmin.PutJSON(t, group, map[string]string{"owner": tenant.email}), http.StatusOK)
			expectRole(route.name+" route: transfer back", tenant.email, "owner")
		}
	})

	assertStatus(t, "transfer to a member", tenant.client.PutJSON(t, group, map[string]string{"owner": memberEmail}), http.StatusOK)
	expectRole("transfer", memberEmail, "owner")
	expectRole("transfer", tenant.email, "member")
	assertStatus(t, "transfer back", member.PutJSON(t, group, map[string]string{"owner": tenant.email}), http.StatusOK)
	assertStatus(t, "member leaves", member.Delete(t, group+memberPath(memberEmail)), http.StatusOK)
	// The fixture cleanup deletes the group as its owner.
}
