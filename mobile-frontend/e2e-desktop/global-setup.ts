import { requestSessionTokens } from './smoke-auth';

export default async function globalSetup() {
  await requestSessionTokens();
}
