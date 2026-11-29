export type ResultType = "product" | "category" | "brand";

export interface SearchResult {
  id: string;
  type: ResultType;
  title: string;
  url: string;
}
