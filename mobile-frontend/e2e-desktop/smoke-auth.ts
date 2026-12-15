// Credentials and API login shared by the desktop split smoke spec and its
// global setup.
import { request as playwrightRequest, type APIRequestContext } from '@playwright/test';

export type Credentials = {
  email: string;
  password: string;
};

export const baseURL = process.env.DESKTOP_BASE_URL || 'http://localhost:3000';
const trustedDesktopHosts = new Set(['localhost', '127.0.0.1', 'frontend']);

function isTrustedDesktopBaseURL(url: string) {
  try {
    const { hostname, protocol } = new URL(url);
    return (protocol === 'http:' || protocol === 'https:') && trustedDesktopHosts.has(hostname);
  } catch {
    return false;
  }
}

export const isLocalDesktopBaseURL = isTrustedDesktopBaseURL(baseURL);

function requireEnv(name: string) {
  const value = process.env[name];
  return typeof value === 'string' && value.length > 0;
}

function assertDesktopSmokeCredentialConfig() {
  if (isLocalDesktopBaseURL) {
    return;
  }

  const requiredVars = [
    'DESKTOP_SMOKE_USER_EMAIL',
    'DESKTOP_SMOKE_USER_PASSWORD',
    'DESKTOP_SMOKE_ORG_ADMIN_EMAIL',
    'DESKTOP_SMOKE_ORG_ADMIN_PASSWORD',
    'DESKTOP_SMOKE_SYS_ADMIN_EMAIL',
    'DESKTOP_SMOKE_SYS_ADMIN_PASSWORD',
  ];
  const missingVars = requiredVars.filter((name) => !requireEnv(name));

  if (missingVars.length > 0) {
    throw new Error(
      `Set explicit DESKTOP_SMOKE_* credentials for non-local runs. Missing: ${missingVars.join(', ')}`
    );
  }
}

assertDesktopSmokeCredentialConfig();

export const credentials = {
  user: {
    email: process.env.DESKTOP_SMOKE_USER_EMAIL || 'user@sesamefs.local',
    password: process.env.DESKTOP_SMOKE_USER_PASSWORD || 'dev-token-user',
  },
  orgAdmin: {
    email: process.env.DESKTOP_SMOKE_ORG_ADMIN_EMAIL || 'admin@sesamefs.local',
    password: process.env.DESKTOP_SMOKE_ORG_ADMIN_PASSWORD || 'dev-token-admin',
  },
  sysAdmin: {
    email: process.env.DESKTOP_SMOKE_SYS_ADMIN_EMAIL || 'superadmin@sesamefs.local',
    password: process.env.DESKTOP_SMOKE_SYS_ADMIN_PASSWORD || 'dev-token-superadmin',
  },
} satisfies Record<string, Credentials>;

export async function readJSON(response: { json(): Promise<unknown> }) {
  try {
    return await response.json();
  } catch {
    return {};
  }
}

export function getErrorMessage(payload: unknown) {
  if (!payload || typeof payload !== 'object') {
    return '';
  }

  const candidate = payload as Record<string, unknown>;
  const error = candidate.error ?? candidate.error_msg;
  return typeof error === 'string' ? error : '';
}

export async function loginViaAPI(request: APIRequestContext, user: Credentials) {
  const response = await request.post('/api2/auth-token/', {
    form: {
      username: user.email,
      password: user.password,
    },
  });

  const payload = await readJSON(response) as Record<string, unknown>;
  if (!response.ok()) {
    throw new Error(`API login failed for ${user.email}: ${getErrorMessage(payload) || response.status()}`);
  }

  const token = payload.token;
  if (typeof token !== 'string' || token.length === 0) {
    throw new Error(`API login for ${user.email} did not return a token`);
  }

  return token;
}

export type SmokeRole = keyof typeof credentials;

const sessionTokensEnv = 'DESKTOP_SMOKE_SESSION_TOKENS';

// /api2/auth-token/ is rate limited per IP (burst of 10). The global setup
// requests one token per role for the whole run and hands it to the workers
// through the environment, which they inherit.
export async function requestSessionTokens() {
  const request = await playwrightRequest.newContext({ baseURL });
  try {
    const tokens: Record<string, string> = {};
    for (const role of Object.keys(credentials) as SmokeRole[]) {
      tokens[role] = await loginViaAPI(request, credentials[role]);
    }
    process.env[sessionTokensEnv] = JSON.stringify(tokens);
  } finally {
    await request.dispose();
  }
}

export function sessionToken(role: SmokeRole) {
  const tokens = JSON.parse(process.env[sessionTokensEnv] || '{}') as Record<string, unknown>;
  const token = tokens[role];
  if (typeof token !== 'string' || token.length === 0) {
    throw new Error(`No session token for ${role}: run this spec with playwright.desktop-split.config.ts`);
  }
  return token;
}

export function dedicatedSessionToken(request: APIRequestContext, role: SmokeRole) {
  return loginViaAPI(request, credentials[role]);
}
