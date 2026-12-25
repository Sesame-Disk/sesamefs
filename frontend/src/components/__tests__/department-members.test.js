import React from 'react';
import ReactDOM from 'react-dom';
import { act } from 'react-dom/test-utils';
import AddMemberDialog from '../dialog/org-add-member-dialog';
import { MemberItem as OrgMemberItem } from '../../pages/org-admin/org-department-item';
import SysMemberItem from '../../pages/sys-admin/departments/member-item';
import toaster from '../toast';
import { seafileAPI } from '../../utils/seafile-api';

jest.mock('../../utils/seafile-api', () => ({ seafileAPI: { orgAdminAddGroupMember: jest.fn() } }));
jest.mock('../toast', () => ({ __esModule: true, default: { danger: jest.fn() } }));
jest.mock('../single-selector', () => () => <i className="role-selector"></i>);
jest.mock('../user-select', () => {
  const { Component } = jest.requireActual('react');
  return class UserSelect extends Component {
    clearSelect = () => {};
    render() {
      return <button className="pick-user" onClick={() => this.props.onSelectChange({ email: 'a@example.com' })}></button>;
    }
  };
});

let container;
beforeEach(() => {
  jest.clearAllMocks();
  container = document.createElement('div');
  document.body.appendChild(container);
});
afterEach(() => {
  ReactDOM.unmountComponentAtNode(container);
  container.remove();
});

describe.each([['organization', OrgMemberItem], ['system', SysMemberItem]])('%s administration', (name, MemberItem) => {
  test.each([['Owner', 0], ['Member', 1]])('shows a department member with role %s', async (role, controls) => {
    await act(async () => {
      ReactDOM.render(
        <table><tbody>
          <MemberItem
            member={{ email: 'a@example.com', name: 'Ana', role, avatar_url: '' }} groupID="g" isItemFreezed={false}
            onMemberChanged={() => {}} showDeleteMemberDialog={() => {}} toggleItemFreezed={() => {}}
          />
        </tbody></table>, container);
    });
    expect(container.textContent).toContain('Ana');
    expect(container.textContent.includes('Owner')).toBe(role === 'Owner');
    expect(container.querySelectorAll('.role-selector')).toHaveLength(controls);
    expect(container.querySelectorAll('.sf2-icon-x3')).toHaveLength(controls);
  });
});

describe('adding a department member', () => {
  const submit = async () => {
    const props = { groupID: 'g', toggle: jest.fn(), onMemberChanged: jest.fn() };
    await act(async () => { ReactDOM.render(<AddMemberDialog {...props} />, container); });
    await act(async () => container.querySelector('.pick-user').click());
    await act(async () => container.querySelector('.btn-primary').click());
    return props;
  };

  test('refreshes the list and closes on success', async () => {
    seafileAPI.orgAdminAddGroupMember.mockResolvedValue({ data: { success: true } });
    const props = await submit();
    expect(toaster.danger).not.toHaveBeenCalled();
    expect(props.onMemberChanged).toHaveBeenCalledTimes(1);
    expect(props.toggle).toHaveBeenCalledTimes(1);
  });

  test('shows the reason and stays open on refusal', async () => {
    seafileAPI.orgAdminAddGroupMember.mockRejectedValue({ response: { status: 400, data: { error: 'already a member' } } });
    const props = await submit();
    expect(toaster.danger).toHaveBeenCalledWith('already a member');
    expect(props.onMemberChanged).not.toHaveBeenCalled();
    expect(props.toggle).not.toHaveBeenCalled();
  });
});
