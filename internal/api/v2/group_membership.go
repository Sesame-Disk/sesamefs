package v2

import (
	"errors"
	"net/http"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	"github.com/gin-gonic/gin"

	dbpkg "github.com/Sesame-Disk/sesamefs/internal/db"
)

const (
	groupRoleOwner  = "owner"
	groupRoleAdmin  = "admin"
	groupRoleMember = "member"
)

var (
	errNotGroupMember     = errors.New("user is not a member of the group")
	errAlreadyGroupMember = errors.New("User is already a member of this group.")
	errGroupOwnerFixed    = errors.New("the owner changes only by transferring the group")
)

type sessionProvider interface{ Session() *gocql.Session }

func canManageGroup(role string) bool {
	return role == groupRoleOwner || role == groupRoleAdmin
}

// callerGroupRole returns the caller's role in a group of their organization.
// group_members is not keyed by organization, so the group is looked up in the
// caller's first; a group of another organization returns gocql.ErrNotFound.
func callerGroupRole(db sessionProvider, orgID, groupID, userID string) (groupName, role string, err error) {
	if err := db.Session().Query(`
		SELECT name FROM groups WHERE org_id = ? AND group_id = ?
	`, orgID, groupID).Scan(&groupName); err != nil {
		return "", "", err
	}
	role, err = groupMemberRole(db, groupID, userID)
	return groupName, role, err
}

func groupMemberRole(db sessionProvider, groupID, userID string) (string, error) {
	var role string
	err := db.Session().Query(`
		SELECT role FROM group_members WHERE group_id = ? AND user_id = ?
	`, groupID, userID).Scan(&role)
	if errors.Is(err, gocql.ErrNotFound) {
		return "", errNotGroupMember
	}
	return role, err
}

// orgUserIDByEmail answers for a user of another organization as for one that
// does not exist, so callers cannot tell them apart.
func orgUserIDByEmail(db sessionProvider, orgID, email string) (string, error) {
	var userID, userOrgID string
	if err := db.Session().Query(`
		SELECT user_id, org_id FROM users_by_email WHERE email = ?
	`, email).Scan(&userID, &userOrgID); err != nil {
		return "", err
	}
	if userOrgID != orgID {
		return "", gocql.ErrNotFound
	}
	return userID, nil
}

// changeGroupMemberRole switches an existing member between admin and member.
// CQL UPDATE creates missing rows, so membership is read first.
func changeGroupMemberRole(db sessionProvider, orgID, groupID, userID string, isAdmin bool) (string, error) {
	current, err := groupMemberRole(db, groupID, userID)
	if err != nil {
		return "", err
	}
	if current == groupRoleOwner {
		return "", errGroupOwnerFixed
	}
	role := groupRoleMember
	if isAdmin {
		role = groupRoleAdmin
	}
	batch := db.Session().Batch(gocql.LoggedBatch)
	batch.Query(`
		UPDATE group_members SET role = ? WHERE group_id = ? AND user_id = ?
	`, role, groupID, userID)
	batch.Query(`
		UPDATE groups_by_member SET role = ? WHERE org_id = ? AND user_id = ? AND group_id = ?
	`, role, orgID, userID, groupID)
	return role, batch.Exec()
}

// bindGroupRoleChange reads is_admin. A missing or null value is an error: as a
// plain bool it would demote the member. It answers the request when it fails.
func bindGroupRoleChange(c *gin.Context) (isAdmin, ok bool) {
	var req struct {
		IsAdmin *bool `json:"is_admin"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return false, false
	}
	if req.IsAdmin == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "is_admin is required"})
		return false, false
	}
	return *req.IsAdmin, true
}

// transferGroupOwnership makes newOwnerID the only owner. It demotes the members
// who are owners now instead of the recorded creator, who may have left the group:
// CQL UPDATE would add them back.
func transferGroupOwnership(db sessionProvider, orgID, groupID, newOwnerID string, group dbpkg.AdminGroupProjectionRow) error {
	var previousOwners []string
	var memberID, role string
	iter := db.Session().Query(`
		SELECT user_id, role FROM group_members WHERE group_id = ?
	`, groupID).Iter()
	for iter.Scan(&memberID, &role) {
		if role == groupRoleOwner && memberID != newOwnerID {
			previousOwners = append(previousOwners, memberID)
		}
	}
	if err := iter.Close(); err != nil {
		return err
	}

	now := time.Now()
	group.CreatorID = newOwnerID
	group.OwnerEmail, group.OwnerName = dbpkg.ResolveAdminGroupOwnerFields(db.Session(), orgID, newOwnerID)

	batch := db.Session().Batch(gocql.LoggedBatch)
	batch.Query(`
		UPDATE groups SET creator_id = ?, updated_at = ? WHERE org_id = ? AND group_id = ?
	`, newOwnerID, now, orgID, groupID)
	for _, ownerID := range previousOwners {
		batch.Query(`
			UPDATE group_members SET role = ? WHERE group_id = ? AND user_id = ?
		`, groupRoleMember, groupID, ownerID)
		batch.Query(`
			UPDATE groups_by_member SET role = ? WHERE org_id = ? AND user_id = ? AND group_id = ?
		`, groupRoleMember, orgID, ownerID, groupID)
	}
	batch.Query(`
		INSERT INTO group_members (group_id, user_id, role, added_at)
		VALUES (?, ?, ?, ?)
	`, groupID, newOwnerID, groupRoleOwner, now)
	batch.Query(`
		INSERT INTO groups_by_member (org_id, user_id, group_id, group_name, role, added_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, orgID, newOwnerID, groupID, group.Name, groupRoleOwner, now)
	addAdminGroupReadModelUpsertQuery(batch, group)
	return batch.Exec()
}

// addNewGroupMember refuses existing members, whose role the insert would reset.
func addNewGroupMember(db sessionProvider, orgID, groupID, userID, groupName, role string) error {
	_, err := groupMemberRole(db, groupID, userID)
	if err == nil {
		return errAlreadyGroupMember
	}
	if !errors.Is(err, errNotGroupMember) {
		return err
	}
	return upsertGroupMember(db, orgID, groupID, userID, groupName, role, time.Now())
}

// removeNonOwnerGroupMember keeps the group's owner. Removing a user who is not
// a member succeeds.
func removeNonOwnerGroupMember(db sessionProvider, orgID, groupID, userID string) error {
	role, err := groupMemberRole(db, groupID, userID)
	if err != nil && !errors.Is(err, errNotGroupMember) {
		return err
	}
	if role == groupRoleOwner {
		return errGroupOwnerFixed
	}
	return deleteGroupMember(db, orgID, groupID, userID)
}

// respondGroupRoleChangeError reports whether it answered the request.
func respondGroupRoleChangeError(c *gin.Context, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, errNotGroupMember):
		c.JSON(http.StatusNotFound, gin.H{"error": "member not found"})
	case errors.Is(err, errGroupOwnerFixed):
		c.JSON(http.StatusForbidden, gin.H{"error": "cannot change the role of the group owner"})
	default:
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update member role"})
	}
	return true
}
