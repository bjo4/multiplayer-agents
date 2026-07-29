import { render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { beforeEach, describe, expect, it, vi } from "vitest";

vi.mock("./api", async (importOriginal) => {
  const original = await importOriginal<typeof import("./api")>();
  return { ...original, api: { bootstrap: vi.fn(), login: vi.fn(), authConfig: vi.fn() } };
});

const { api, APIError } = await import("./api");
const { Auth } = await import("./app");

const USER = { id: "u-1", email: "owner@example.test", name: "Owner", installationAdmin: true };
const PASSWORD = "correct-horse-battery-staple";

function renderAuth() {
  const onAuthenticated = vi.fn();
  render(<Auth onAuthenticated={onAuthenticated} />);
  return onAuthenticated;
}

async function fillAndSubmit(button: string, withName: boolean) {
  if (withName) await userEvent.type(screen.getByLabelText(/display name/i), "Owner");
  await userEvent.type(screen.getByLabelText(/email/i), "owner@example.test");
  await userEvent.type(screen.getByLabelText(/password/i), PASSWORD);
  await userEvent.click(screen.getByRole("button", { name: button }));
}

beforeEach(() => {
  vi.mocked(api.bootstrap).mockReset();
  vi.mocked(api.login).mockReset();
  vi.mocked(api.authConfig).mockResolvedValue({ passwordLogin: true, oidcEnabled: false });
  window.history.replaceState({}, "", "/");
});

describe("Auth", () => {
  it("starts in first-run mode and asks for a display name", () => {
    renderAuth();
    expect(screen.getByRole("heading", { name: "Create the installation owner" })).toBeInTheDocument();
    expect(screen.getByLabelText(/display name/i)).toBeInTheDocument();
  });

  it("drops the display name field when switched to sign-in", async () => {
    renderAuth();
    await userEvent.click(screen.getByRole("button", { name: /already configured/i }));
    expect(screen.getByRole("heading", { name: "Sign in" })).toBeInTheDocument();
    expect(screen.queryByLabelText(/display name/i)).toBeNull();
  });

  it("bootstraps the installation owner and hands the user upward", async () => {
    vi.mocked(api.bootstrap).mockResolvedValue({ user: USER });
    const onAuthenticated = renderAuth();

    await fillAndSubmit("Initialize platform", true);

    expect(api.bootstrap).toHaveBeenCalledWith({
      name: "Owner",
      email: "owner@example.test",
      password: PASSWORD,
    });
    expect(onAuthenticated).toHaveBeenCalledWith(USER);
  });

  it("signs in without sending a name", async () => {
    vi.mocked(api.login).mockResolvedValue({ user: USER });
    const onAuthenticated = renderAuth();

    await userEvent.click(screen.getByRole("button", { name: /already configured/i }));
    await fillAndSubmit("Sign in", false);

    expect(api.login).toHaveBeenCalledWith({ email: "owner@example.test", password: PASSWORD });
    expect(onAuthenticated).toHaveBeenCalledWith(USER);
  });

  it("falls back to sign-in when the installation is already bootstrapped", async () => {
    vi.mocked(api.bootstrap).mockRejectedValue(
      new APIError("Installation already bootstrapped", 409, "already_bootstrapped"),
    );
    const onAuthenticated = renderAuth();

    await fillAndSubmit("Initialize platform", true);

    expect(screen.getByRole("heading", { name: "Sign in" })).toBeInTheDocument();
    expect(
      screen.getByText("This installation is already configured. Sign in instead."),
    ).toBeInTheDocument();
    expect(onAuthenticated).not.toHaveBeenCalled();
  });

  it("shows the server message and stays put on a failed sign-in", async () => {
    vi.mocked(api.login).mockRejectedValue(
      new APIError("Invalid credentials.", 401, "invalid_credentials"),
    );
    const onAuthenticated = renderAuth();

    await userEvent.click(screen.getByRole("button", { name: /already configured/i }));
    await fillAndSubmit("Sign in", false);

    expect(screen.getByText("Invalid credentials.")).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "Sign in" })).toBeInTheDocument();
    expect(onAuthenticated).not.toHaveBeenCalled();
  });
});

describe("Auth single sign-on", () => {
  it("offers no SSO entry point when the installation has none", async () => {
    renderAuth();
    await waitFor(() => expect(api.authConfig).toHaveBeenCalled());
    expect(screen.queryByRole("link")).toBeNull();
  });

  it("links to the provider redirect with the configured label", async () => {
    vi.mocked(api.authConfig).mockResolvedValue({
      passwordLogin: true,
      oidcEnabled: true,
      oidcLabel: "Example ID",
    });
    renderAuth();

    const link = await screen.findByRole("link", { name: /Continue with Example ID/ });
    // A full navigation, not a fetch: the provider redirect must own the tab.
    expect(link).toHaveAttribute("href", "/api/v1/auth/oidc/start");
  });

  it("falls back to a generic label", async () => {
    vi.mocked(api.authConfig).mockResolvedValue({ passwordLogin: true, oidcEnabled: true });
    renderAuth();
    expect(await screen.findByRole("link", { name: /single sign-on/ })).toBeInTheDocument();
  });

  it("still offers password sign-in when the auth config cannot be read", async () => {
    vi.mocked(api.authConfig).mockRejectedValue(new Error("offline"));
    renderAuth();
    await waitFor(() => expect(api.authConfig).toHaveBeenCalled());
    expect(screen.getByLabelText(/email/i)).toBeInTheDocument();
    expect(screen.queryByRole("link")).toBeNull();
  });

  it("shows the reason a federated sign-in was refused", async () => {
    window.history.replaceState({}, "", "/?ssoError=This+email+domain+is+not+allowed+to+sign+in.");
    renderAuth();
    expect(
      await screen.findByText("This email domain is not allowed to sign in."),
    ).toBeInTheDocument();
  });
});
