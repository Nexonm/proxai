'use strict';

const path = require('path');
const { createRequire } = require('module');

function firstNonEmpty(...values) {
  for (const value of values) {
    if (typeof value === 'string' && value.trim() !== '') {
      return value.trim();
    }
  }
}

function resolveAppRequire() {
  const explicitPackageJson = firstNonEmpty(process.env.APP_PROXY_APP_PACKAGE_JSON);
  const packageJsonPath =
    explicitPackageJson ||
    path.resolve(
      path.dirname(process.execPath),
      '..',
      'Resources',
      'app.asar',
      'package.json'
    );

  return createRequire(packageJsonPath);
}

function resolveUndici() {
  const explicitModule = firstNonEmpty(process.env.APP_PROXY_UNDICI_MODULE);
  if (explicitModule) {
    return require(explicitModule);
  }

  try {
    return require('undici');
  } catch (_) {
    return resolveAppRequire()('undici');
  }
}

function enableFetchProxy() {
  const proxyUrl = firstNonEmpty(
    process.env.APP_PROXY_URL,
    process.env.HTTPS_PROXY,
    process.env.HTTP_PROXY,
    process.env.https_proxy,
    process.env.http_proxy
  );

  if (!proxyUrl) {
    return;
  }

  try {
    const undici = resolveUndici();
    if (
      typeof undici.setGlobalDispatcher === 'function' &&
      typeof undici.EnvHttpProxyAgent === 'function'
    ) {
      undici.setGlobalDispatcher(new undici.EnvHttpProxyAgent());
      process.env.APP_FETCH_PROXY_ACTIVE = '1';
    }
  } catch (error) {
    console.error(`[app-proxy] failed to enable fetch proxy: ${error.message}`);
  }
}

enableFetchProxy();
