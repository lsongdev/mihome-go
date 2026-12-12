import { useEffect, useState } from '@lsongdev/scripts/react/index.js';

// A 401 from Xiaomi or a device API is distinct from an expired panel session.
export function usePanelSession() {
  const [signedIn, setSignedIn] = useState(false);
  useEffect(() => {
    const controller = new AbortController();
    let timer;
    const expired = () => location.replace('/auth/login?error=expired');
    const refresh = async () => {
      try {
        const response = await fetch('/auth/session', { signal: controller.signal });
        if (response.headers.get('X-Panel-Auth') === 'required') {
          expired();
          return;
        }
        const seconds = response.headers.get('X-Panel-Session-Seconds');
        if (seconds === null) return;
        setSignedIn(true);
        clearTimeout(timer);
        timer = setTimeout(expired, (Number(seconds) + 2) * 1000);
      } catch {
        // API requests can still detect an expired session after reconnecting.
      }
    };
    const restored = event => {
      if (event.persisted) refresh();
    };
    addEventListener('panel:session-expired', expired);
    addEventListener('pageshow', restored);
    refresh();
    return () => {
      controller.abort();
      clearTimeout(timer);
      removeEventListener('panel:session-expired', expired);
      removeEventListener('pageshow', restored);
    };
  }, []);
  return signedIn;
}
