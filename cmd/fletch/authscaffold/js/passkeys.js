// Passkey ceremonies for the auth module. It uses data attributes, not inline
// scripts, so it works under a strict CSP; with Alpine's CSP build, the same
// actions are registered as Alpine.data("passkeys").
const post = async (url, csrf, body) => {
  const res = await fetch(url, {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json", "X-CSRF-Token": csrf },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || "The passkey request failed.");
  return data;
};

const supported = () =>
  typeof PublicKeyCredential !== "undefined" &&
  typeof PublicKeyCredential.parseCreationOptionsFromJSON === "function";

export async function registerPasskey(csrf) {
  const options = PublicKeyCredential.parseCreationOptionsFromJSON(
    await post("/auth/passkeys/register/begin", csrf),
  );
  const credential = await navigator.credentials.create({ publicKey: options });
  return post("/auth/passkeys/register/finish", csrf, credential.toJSON());
}

export async function loginWithPasskey(csrf, next) {
  const options = PublicKeyCredential.parseRequestOptionsFromJSON(
    await post("/auth/passkeys/login/begin", csrf),
  );
  const credential = await navigator.credentials.get({ publicKey: options });
  const query = next ? "?next=" + encodeURIComponent(next) : "";
  return post("/auth/passkeys/login/finish" + query, csrf, credential.toJSON());
}

const run = async (button, action) => {
  const error = document.querySelector("[data-passkey-error]");
  if (error) error.hidden = true;
  try {
    if (!supported()) throw new Error("This browser does not support passkeys.");
    const { redirect } = await action(button.dataset.passkeyCsrf, button.dataset.passkeyNext);
    window.location.assign(redirect || "/");
  } catch (err) {
    if (error) {
      error.textContent = err.name === "NotAllowedError" ? "The passkey request was cancelled." : err.message;
      error.hidden = false;
    }
  }
};

document.addEventListener("click", (event) => {
  const button = event.target.closest("[data-passkey-register], [data-passkey-login]");
  if (!button) return;
  event.preventDefault();
  run(button, "passkeyRegister" in button.dataset ? registerPasskey : loginWithPasskey);
});

document.addEventListener("alpine:init", () => {
  window.Alpine.data("passkeys", () => ({
    register() { return run(this.$el, registerPasskey); },
    login() { return run(this.$el, loginWithPasskey); },
  }));
});
