import { AcmeClient, type ClientOptions } from "@acme/sdk";

const options: ClientOptions = {
  baseUrl: import.meta.env.VITE_API_URL,
  timeoutMs: 8000,
};

export const api = new AcmeClient(options);

export async function listProjects(teamId: string) {
  const page = await api.projects.list({ teamId, limit: 50 });
  return page.items;
}
