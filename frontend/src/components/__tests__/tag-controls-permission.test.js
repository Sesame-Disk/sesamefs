import React from 'react';
import ReactDOM from 'react-dom';
import { act } from 'react-dom/test-utils';
import DirListView from '../dir-view-mode/dir-list-view';
import DirGridView from '../dir-view-mode/dir-grid-view';
import DirColumnView from '../dir-view-mode/dir-column-view';
import DetailListView from '../dirent-detail/detail-list-view';
import { seafileAPI } from '../../utils/seafile-api';

jest.mock('../../utils/seafile-api', () => ({ seafileAPI: { listTaggedFiles: jest.fn() } }));
jest.mock('../modal-portal', () => ({ children }) => children);
jest.mock('../dirent-list-view/dirent-list-view', () => () => null);
jest.mock('../dirent-grid-view/dirent-grid-view', () => () => null);
jest.mock('../dir-view-mode/dir-column-nav', () => () => null);
jest.mock('../dir-view-mode/dir-column-file', () => () => null);
jest.mock('../popover/edit-filetag-popover', () => () => null);
jest.mock('../dialog/extra-attributes-dialog', () => () => null);
jest.mock('../dialog/confirm-apply-folder-properties-dialog', () => () => null);
jest.mock('../icon', () => () => <i className="edit-tags" />);

// The server decides. "user_perm" names only one of the user's shares, so the
// controls must not be derived from it.
const cases = [
  ['rw', true],
  ['r', false],
  ['custom-perm-1', false],
  ['custom-perm-1', true], // another share adds "modify"
];

let container;

const render = (element) => act(async () => {
  ReactDOM.render(element, container);
});

beforeEach(() => {
  container = document.createElement('div');
  document.body.appendChild(container);
});

afterEach(() => {
  ReactDOM.unmountComponentAtNode(container);
  container.remove();
  delete window.custom_permission;
});

describe.each(cases)('tag controls with user_perm %s and can_modify_tags %s', (permission, canModify) => {
  beforeEach(() => {
    window.custom_permission = { id: 'perm-1', permission: { upload: true, download: true, modify: false } };
    seafileAPI.listTaggedFiles.mockResolvedValue({
      data: { tagged_files: [{ file_tag_id: 1, parent_path: '/', filename: 'a.txt', size: 1, mtime: 1 }] }
    });
  });

  test.each([['list', DirListView], ['grid', DirGridView], ['column', DirColumnView]])('%s view lists tagged files and offers removal only to writers', async (name, View) => {
    await render(
      <View
        path="/" repoID="repo" userPerm={permission} canModifyTags={canModify} isRepoInfoBarShow={true} direntList={[{}]}
        usedRepoTags={[{ id: 1, name: 'tag', color: '#fff', fileCount: 1 }]}
      />
    );
    await act(async () => {
      container.querySelector('.used-tag-files').click();
    });
    expect(container.querySelector('a[title="a.txt"]')).not.toBeNull();
    expect(container.querySelectorAll('[title="Delete"]')).toHaveLength(canModify ? 1 : 0);
  });

  test('details panel shows the tags and offers editing only to writers', async () => {
    await render(
      <DetailListView
        repoInfo={{ repo_name: 'lib' }} repoID="repo" repoTags={[]} dirent={{ name: 'a.txt' }} direntType="file"
        direntDetail={{ size: 1, last_modified: '2026-12-24', permission, can_modify_tags: canModify }} path="/"
        fileTagList={[{ id: 1, name: 'tag', color: '#fff' }]} onFileTagChanged={() => {}}
      />
    );
    expect(container.querySelector('.file-tag-container .tag-name').textContent).toBe('tag');
    expect(container.querySelectorAll('.edit-tags')).toHaveLength(canModify ? 1 : 0);
  });
});
