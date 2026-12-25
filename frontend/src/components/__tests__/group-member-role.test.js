import React from 'react';
import ReactDOM from 'react-dom';
import { act } from 'react-dom/test-utils';
import GroupMembers from '../group-members';
import { seafileAPI } from '../../utils/seafile-api';

jest.mock('../../utils/seafile-api', () => ({ seafileAPI: { setGroupAdmin: jest.fn() } }));
let mockSelect;
jest.mock('../single-selector', () => (props) => {
  mockSelect = (value) => props.selectOption(props.options.find(option => option.value === value));
  return null;
});

test.each([['Admin', 'Member', false], ['Member', 'Admin', true]])('changing %s to %s sends isAdmin %s', async (from, to, isAdmin) => {
  seafileAPI.setGroupAdmin.mockResolvedValue({ data: {} });
  const container = document.createElement('div');
  await act(async () => {
    ReactDOM.render(
      <GroupMembers
        groupMembers={[{ email: 'a@example.com', name: 'a', role: from }]} groupID="g" isOwner={true} isItemFreezed={false}
        toggleItemFreezed={() => {}} changeMember={() => {}} deleteMember={() => {}}
      />, container);
  });
  await act(async () => mockSelect(to));
  // The API client coerces the value, and any non-empty string is true.
  expect(seafileAPI.setGroupAdmin).toHaveBeenLastCalledWith('g', 'a@example.com', isAdmin);
  ReactDOM.unmountComponentAtNode(container);
});
